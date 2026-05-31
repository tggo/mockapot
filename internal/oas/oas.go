// Package oas loads OpenAPI 3 / Swagger 2 specs and answers a request with
// the documented response: the spec's own example if there is one, otherwise
// data generated from the response schema. Same idea as muonsoft/openapi-mock
// (which cannot be imported: its code is under internal/).
package oas

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"gopkg.in/yaml.v3"
)

// Spec is one loaded document with its router.
type Spec struct {
	Name   string
	Doc    *openapi3.T
	router routers.Router
}

// Match is a request resolved to an operation of a spec.
type Match struct {
	Spec      *Spec
	Op        *openapi3.Operation
	Path      string // template, e.g. /pets/{id}
	Status    int
	MediaType string
	Schema    *openapi3.Schema
	Example   any // nil when the spec has none
}

// Load reads one spec file. Swagger 2 is converted to OpenAPI 3.
func Load(path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc *openapi3.T
	if isSwagger2(raw) {
		// openapi2.T only has json tags, so go YAML → generic → JSON → struct.
		var probe map[string]any
		if err := yaml.Unmarshal(raw, &probe); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		js, err := json.Marshal(probe)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		var d2 openapi2.T
		if err := json.Unmarshal(js, &d2); err != nil {
			return nil, fmt.Errorf("%s: swagger 2: %w", path, err)
		}
		if doc, err = openapi2conv.ToV3(&d2); err != nil {
			return nil, fmt.Errorf("%s: swagger 2 → 3: %w", path, err)
		}
	} else {
		loader := openapi3.NewLoader()
		loader.IsExternalRefsAllowed = true
		if doc, err = loader.LoadFromFile(path); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	// Match on path only: the mock answers whatever host the service calls.
	doc.Servers = openapi3.Servers{{URL: basePath(doc)}}
	r, err := gorillamux.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("%s: router: %w", path, err)
	}
	if len(raw) > 1<<20 {
		// Parsing a big spec allocates ~100x its size in short-lived garbage
		// (GHES 12 MB: 1.1 GB allocated, 73 MB live). Go would keep that
		// memory mapped for good; hand it back so RSS settles near the live size.
		runtime.GC()
		debug.FreeOSMemory()
	}
	return &Spec{Name: filepath.Base(path), Doc: doc, router: r}, nil
}

// isSwagger2 reads only the top-level "swagger" key. Decoding a whole 12 MB
// spec into a map just to look for it doubled the load-time garbage.
func isSwagger2(raw []byte) bool {
	var top struct {
		Swagger string `json:"swagger" yaml:"swagger"`
	}
	if json.Valid(raw) {
		return json.Unmarshal(raw, &top) == nil && top.Swagger != ""
	}
	return yaml.Unmarshal(raw, &top) == nil && top.Swagger != ""
}

// basePath keeps the path part of the first server URL (e.g. /api/v1).
func basePath(doc *openapi3.T) string {
	if len(doc.Servers) == 0 {
		return "/"
	}
	// Fill server variables ({protocol}://{hostname}/api/v3) with their defaults first.
	raw := doc.Servers[0].URL
	for name, v := range doc.Servers[0].Variables {
		if v != nil {
			raw = strings.ReplaceAll(raw, "{"+name+"}", v.Default)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" {
		return "/"
	}
	return u.Path
}

// Find resolves r to an operation in the spec and picks the response to send:
// the lowest 2xx, else "default".
func (s *Spec) Find(r *http.Request) (*Match, bool) {
	// The router compares the host too; strip it to match on the path.
	rr := r.Clone(context.Background())
	rr.URL = &url.URL{Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	rr.Host = ""
	route, _, err := s.router.FindRoute(rr)
	if err != nil {
		return nil, false
	}
	m := &Match{Spec: s, Op: route.Operation, Path: route.Path, Status: http.StatusOK}
	if route.Operation.Responses == nil {
		return m, true
	}
	codes := make([]string, 0)
	for code := range route.Operation.Responses.Map() {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	pick := ""
	for _, c := range codes {
		if strings.HasPrefix(c, "2") {
			pick = c
			break
		}
	}
	if pick == "" && route.Operation.Responses.Default() != nil {
		pick = "default"
	}
	if pick == "" {
		return m, true
	}
	if n, err := strconv.Atoi(pick); err == nil {
		m.Status = n
	}
	resp := route.Operation.Responses.Value(pick)
	if resp == nil || resp.Value == nil {
		return m, true
	}
	if mt, c := jsonContent(resp.Value.Content); c != nil {
		m.MediaType = mt
		if c.Schema != nil {
			m.Schema = c.Schema.Value
		}
		m.Example = example(c)
	}
	return m, true
}

// jsonContent picks the JSON body of a response: application/json first,
// then any */*+json (vnd.github+json, hal+json, problem+json), then */*.
// Parameters such as "; charset=utf-8" are ignored. Ties go by name, so the
// pick is the same on every run.
func jsonContent(content openapi3.Content) (string, *openapi3.MediaType) {
	names := make([]string, 0, len(content))
	for n := range content {
		names = append(names, n)
	}
	sort.Strings(names)
	best, bestRank := "", 99
	for _, n := range names {
		base, _, _ := strings.Cut(n, ";")
		base = strings.ToLower(strings.TrimSpace(base))
		rank := 99
		switch {
		case base == "application/json":
			rank = 0
		case strings.HasSuffix(base, "+json"):
			rank = 1
		case base == "*/*" || base == "application/*":
			rank = 2
		}
		if rank < bestRank && content[n] != nil {
			best, bestRank = n, rank
		}
	}
	if best == "" {
		return "", nil
	}
	mt, _, _ := strings.Cut(best, ";")
	mt = strings.TrimSpace(mt)
	if bestRank == 2 {
		mt = "application/json"
	}
	return mt, content[best]
}

func example(c *openapi3.MediaType) any {
	if c.Example != nil {
		return c.Example
	}
	// Examples is a map: take the first by name, or every run picks another.
	names := make([]string, 0, len(c.Examples))
	for n := range c.Examples {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if e := c.Examples[n]; e != nil && e.Value != nil && e.Value.Value != nil {
			return e.Value.Value
		}
	}
	if c.Schema != nil && c.Schema.Value != nil && c.Schema.Value.Example != nil {
		return c.Schema.Value.Example
	}
	return nil
}

// Body returns the JSON body for the match: the example, else generated data.
// Generation is seeded by the request path, so the same URL gives the same data.
func (m *Match) Body(r *http.Request) ([]byte, error) {
	if m.Schema == nil && m.Example == nil {
		return nil, nil
	}
	v := m.Example
	if v == nil {
		h := fnv.New64a()
		h.Write([]byte(r.Method + " " + r.URL.RequestURI()))
		g := &gen{rnd: rand.New(rand.NewPCG(h.Sum64(), 0))}
		v = g.value(m.Schema, "", 0)
	}
	return json.MarshalIndent(v, "", "  ")
}

type gen struct{ rnd *rand.Rand }

func (g *gen) value(s *openapi3.Schema, name string, depth int) any {
	if s == nil || depth > 6 {
		return nil
	}
	if s.Example != nil {
		return s.Example
	}
	if len(s.Enum) > 0 {
		return s.Enum[g.rnd.IntN(len(s.Enum))]
	}
	if len(s.AllOf) > 0 {
		out := map[string]any{}
		for _, sub := range s.AllOf {
			if obj, ok := g.value(sub.Value, name, depth+1).(map[string]any); ok {
				for k, v := range obj {
					out[k] = v
				}
			}
		}
		return out
	}
	for _, alt := range [][]*openapi3.SchemaRef{s.OneOf, s.AnyOf} {
		if len(alt) > 0 {
			return g.value(alt[0].Value, name, depth+1)
		}
	}
	switch {
	case s.Type.Is("object") || len(s.Properties) > 0:
		out := map[string]any{}
		keys := make([]string, 0, len(s.Properties))
		for k := range s.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys) // stable order keeps the seeded output stable
		for _, k := range keys {
			out[k] = g.value(s.Properties[k].Value, k, depth+1)
		}
		return out
	case s.Type.Is("array"):
		n := 2 + g.rnd.IntN(2)
		if s.MinItems > uint64(n) {
			n = int(s.MinItems)
		}
		out := make([]any, n)
		for i := range out {
			var item *openapi3.Schema
			if s.Items != nil {
				item = s.Items.Value
			}
			out[i] = g.value(item, name, depth+1)
		}
		return out
	case s.Type.Is("integer"):
		lo, hi := 1, 1000
		if s.Min != nil {
			lo = int(*s.Min)
		}
		if s.Max != nil {
			hi = int(*s.Max)
		}
		if hi <= lo {
			return lo
		}
		return lo + g.rnd.IntN(hi-lo+1)
	case s.Type.Is("number"):
		return float64(g.rnd.IntN(100000)) / 100
	case s.Type.Is("boolean"):
		return g.rnd.IntN(2) == 1
	default:
		return g.str(s, name)
	}
}

func (g *gen) str(s *openapi3.Schema, name string) string {
	switch s.Format {
	case "date-time":
		return fmt.Sprintf("2026-%02d-%02dT10:00:00Z", 1+g.rnd.IntN(12), 1+g.rnd.IntN(28))
	case "date":
		return fmt.Sprintf("2026-%02d-%02d", 1+g.rnd.IntN(12), 1+g.rnd.IntN(28))
	case "email":
		return fmt.Sprintf("user%d@example.com", g.rnd.IntN(1000))
	case "uuid":
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", g.rnd.Uint32(), g.rnd.IntN(1<<16), g.rnd.IntN(1<<12), g.rnd.IntN(1<<12), g.rnd.Uint64()&(1<<48-1))
	case "uri", "url":
		return fmt.Sprintf("https://example.com/%d", g.rnd.IntN(1000))
	}
	if name == "" {
		name = "value"
	}
	return fmt.Sprintf("%s-%d", name, g.rnd.IntN(1000))
}
