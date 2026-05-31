// Package stub reads and writes WireMock-format mapping files and matches
// requests against them. Only the commonly used subset of the format is
// supported: method, url / urlPath / urlPattern / urlPathPattern, header,
// query and body (bodyPatterns) matchers, and a response with status, headers,
// body, jsonBody, base64Body or bodyFileName, optionally templated.
package stub

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Matcher is a WireMock value matcher: exactly one of equalTo, contains,
// matches, doesNotMatch, or (headers and query only) absent.
type Matcher struct {
	EqualTo      *string `json:"equalTo,omitempty"`
	Contains     *string `json:"contains,omitempty"`
	Matches      *string `json:"matches,omitempty"`
	DoesNotMatch *string `json:"doesNotMatch,omitempty"`
	// Absent: true = must not be sent, false = must be sent (any value).
	Absent *bool `json:"absent,omitempty"`
}

var matcherKeys = map[string]bool{"equalTo": true, "contains": true, "matches": true, "doesNotMatch": true, "absent": true}

// UnmarshalJSON rejects what would otherwise match everything without a
// word: an unknown key ("equalto"), no matcher or two, a bad regex.
func (m *Matcher) UnmarshalJSON(b []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	for k := range keys {
		if !matcherKeys[k] {
			return fmt.Errorf("matcher: unknown key %q (supported: equalTo, contains, matches, doesNotMatch, absent)", k)
		}
	}
	if len(keys) != 1 {
		return fmt.Errorf("matcher: want exactly one of equalTo, contains, matches, doesNotMatch, absent; got %d", len(keys))
	}
	type plain Matcher
	if err := json.Unmarshal(b, (*plain)(m)); err != nil {
		return err
	}
	return m.checkRegex()
}

func (m Matcher) ok(v string) bool {
	switch {
	case m.EqualTo != nil:
		return v == *m.EqualTo
	case m.Contains != nil:
		return strings.Contains(v, *m.Contains)
	case m.Matches != nil:
		return fullMatch(*m.Matches, v)
	case m.DoesNotMatch != nil:
		return !fullMatch(*m.DoesNotMatch, v)
	}
	return true
}

// okValue checks a header or query value that may be missing, as WireMock
// does: absent:true wants it missing, absent:false wants it sent, and every
// other matcher fails on a missing value (an empty one is still a value).
func (m Matcher) okValue(v string, present bool) bool {
	if m.Absent != nil {
		return present != *m.Absent
	}
	return present && m.ok(v)
}

func fullMatch(expr, v string) bool {
	re, err := compile("^(?:" + expr + ")$")
	return err == nil && re.MatchString(v)
}

type Request struct {
	Method          string             `json:"method,omitempty"`
	Host            string             `json:"host,omitempty"`           // proxy mode: only requests for this host ("" = any)
	URL             string             `json:"url,omitempty"`            // path + query, exact
	URLPath         string             `json:"urlPath,omitempty"`        // path only, exact
	URLPattern      string             `json:"urlPattern,omitempty"`     // path + query, regex
	URLPathPattern  string             `json:"urlPathPattern,omitempty"` // path only, regex
	Headers         map[string]Matcher `json:"headers,omitempty"`
	QueryParameters map[string]Matcher `json:"queryParameters,omitempty"`
	BodyPatterns    []BodyPattern      `json:"bodyPatterns,omitempty"` // all must match
}

type Response struct {
	Status       int               `json:"status"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         string            `json:"body,omitempty"`
	JSONBody     json.RawMessage   `json:"jsonBody,omitempty"`
	Base64Body   string            `json:"base64Body,omitempty"`   // binary body, standard base64
	BodyFileName string            `json:"bodyFileName,omitempty"` // file under __files, sent byte for byte
	Transformers []string          `json:"transformers,omitempty"` // ["response-template"] turns on {{...}}

	FixedDelayMilliseconds int    `json:"fixedDelayMilliseconds,omitempty"`
	DelayDistribution      *Delay `json:"delayDistribution,omitempty"`
	Fault                  string `json:"fault,omitempty"` // see fault.go
	// Chaos: failures at a given rate, active only with -chaos (chaos.go).
	Chaos []ChaosRule `json:"chaos,omitempty"`

	// Prompt makes the LLM write every answer from this text, the request and
	// the recent requests of the stub's group (see Mapping.Group). Nothing is
	// saved. Cache: the same history + request gets the same answer.
	Prompt string `json:"prompt,omitempty"`
	Cache  bool   `json:"cache,omitempty"`

	// ProxyBaseURL forwards a matching request to the real API (base URL +
	// the request's path and query) and returns its answer, unsaved.
	ProxyBaseURL                  string            `json:"proxyBaseUrl,omitempty"`
	AdditionalProxyRequestHeaders map[string]string `json:"additionalProxyRequestHeaders,omitempty"`
	RemoveProxyRequestHeaders     []string          `json:"removeProxyRequestHeaders,omitempty"`
}

type Mapping struct {
	ID       string   `json:"id,omitempty"`
	Name     string   `json:"name,omitempty"`
	Priority int      `json:"priority,omitempty"` // lower wins, WireMock default 5
	Request  Request  `json:"request"`
	Response Response `json:"response"`

	ServeEventListeners []Listener `json:"serveEventListeners,omitempty"` // webhooks, see webhook.go

	// Group ties stubs together for prompt stubs: a prompt stub sees the
	// recent requests answered by any stub of its group ("" = only itself).
	Group string `json:"group,omitempty"`

	// Metadata is free-form (WireMock's field): presets put the vendor doc
	// link here. Kept as is when the file is read and written.
	Metadata json.RawMessage `json:"metadata,omitempty"`

	file string // where it was loaded from, for logs
}

// Store holds the mappings of one mocks directory (mappings/ + __files/).
type Store struct {
	dir     string
	mu      sync.RWMutex
	all     []*Mapping
	latency atomic.Pointer[float64]
	chaos   atomic.Pointer[float64]
	dice    chaosDice
}

func Open(dir string) (*Store, error) {
	s := &Store{dir: dir}
	return s, s.Reload()
}

// Reload reads every mappings/*.json file again. A file may hold one mapping
// or WireMock's {"mappings": [...]} form.
func (s *Store) Reload() error {
	files, _ := filepath.Glob(filepath.Join(s.dir, "mappings", "*.json"))
	var all []*Mapping
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var many struct {
			Mappings []*Mapping `json:"mappings"`
		}
		if json.Unmarshal(raw, &many) == nil && len(many.Mappings) > 0 {
			for i, m := range many.Mappings {
				if err := m.validate(); err != nil {
					return fmt.Errorf("%s: mappings[%d]: %w", f, i, err)
				}
				m.file = f
			}
			all = append(all, many.Mappings...)
			continue
		}
		var one Mapping
		if err := json.Unmarshal(raw, &one); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := one.validate(); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		one.file = f
		all = append(all, &one)
	}
	sort.SliceStable(all, func(i, j int) bool { return prio(all[i]) < prio(all[j]) })
	s.mu.Lock()
	s.all = all
	s.mu.Unlock()
	return nil
}

func prio(m *Mapping) int {
	if m.Priority == 0 {
		return 5
	}
	return m.Priority
}

func (s *Store) Len() int { s.mu.RLock(); defer s.mu.RUnlock(); return len(s.all) }

// Find returns the first mapping matching r (with its body), or nil.
func (s *Store) Find(r *http.Request, body []byte) *Mapping {
	s.mu.RLock()
	defer s.mu.RUnlock()
	full := r.URL.RequestURI() // once, not per stub
	for _, m := range s.all {
		if matches(m.Request, r, full, body) {
			return m
		}
	}
	return nil
}

func matches(q Request, r *http.Request, full string, body []byte) bool {
	if q.Method != "" && q.Method != "ANY" && !strings.EqualFold(q.Method, r.Method) {
		return false
	}
	if q.Host != "" && !strings.EqualFold(q.Host, hostOf(r)) {
		return false
	}
	switch {
	case q.URL != "" && q.URL != full:
		return false
	case q.URLPath != "" && q.URLPath != r.URL.Path:
		return false
	case q.URLPattern != "" && !Matcher{Matches: &q.URLPattern}.ok(full):
		return false
	case q.URLPathPattern != "" && !Matcher{Matches: &q.URLPathPattern}.ok(r.URL.Path):
		return false
	}
	for k, m := range q.Headers {
		_, present := r.Header[http.CanonicalHeaderKey(k)]
		if !m.okValue(r.Header.Get(k), present) {
			return false
		}
	}
	for k, m := range q.QueryParameters {
		present := r.URL.Query().Has(k)
		if !m.okValue(r.URL.Query().Get(k), present) {
			return false
		}
	}
	for _, p := range q.BodyPatterns {
		if !p.ok(body) {
			return false
		}
	}
	return true
}

// Latency is the factor every delay is multiplied by: 0 = off, 1 = as
// written (the default), 3 = three times slower. See ParseLatency.
func (s *Store) Latency() float64 {
	if p := s.latency.Load(); p != nil {
		return *p
	}
	return 1
}

// SetLatency changes the factor at run time (-latency, admin API).
func (s *Store) SetLatency(f float64) { s.latency.Store(&f) }

// Written is what Store.Write did besides answering.
type Written struct {
	Delay time.Duration // waited, after the latency factor
	Chaos string        // "chaos: 429", "chaos: hang"...; empty for the normal answer
}

// Write sends the mapping's response to request r (whose body is reqBody);
// the request feeds the {{...}} of templated mappings.
func (s *Store) Write(w http.ResponseWriter, r *http.Request, reqBody []byte, m *Mapping) (Written, error) {
	d := Written{Delay: time.Duration(float64(m.Response.delay()) * s.Latency())}
	if err := wait(r.Context(), d.Delay); err != nil {
		return d, fmt.Errorf("client gave up during the delay: %w", err)
	}
	if c := s.pickChaos(m); c != nil {
		var err error
		d.Chaos, err = c.write(r.Context(), w)
		return d, err
	}
	if m.Response.Fault != "" {
		return d, fault(w, m.Response.Fault)
	}
	t := &tctx{r: r, body: reqBody}
	esc, plain := jsonEscape, noEscape
	if !m.templated() {
		t = nil
	}
	tpl := func(v string, e func(string) string) string {
		if t == nil {
			return v
		}
		return t.render(v, e)
	}
	body := []byte(tpl(m.Response.Body, plain))
	switch {
	case len(m.Response.JSONBody) > 0:
		// The file's own indentation leaks into a RawMessage; send it compact.
		var buf bytes.Buffer
		if json.Compact(&buf, m.Response.JSONBody) == nil {
			body = buf.Bytes()
		} else {
			body = m.Response.JSONBody
		}
		// Templates sit inside JSON strings, so inserted values are JSON-escaped.
		body = []byte(tpl(string(body), esc))
		if w.Header().Get("Content-Type") == "" && m.Response.Headers["Content-Type"] == "" {
			w.Header().Set("Content-Type", "application/json")
		}
	case m.Response.Base64Body != "":
		b, err := base64.StdEncoding.DecodeString(m.Response.Base64Body)
		if err != nil {
			return d, fmt.Errorf("base64Body: %w", err)
		}
		body = b
	case m.Response.BodyFileName != "":
		b, err := os.ReadFile(filepath.Join(s.dir, "__files", filepath.Clean("/"+m.Response.BodyFileName)))
		if err != nil {
			return d, err
		}
		body = b
	}
	for k, v := range m.Response.Headers {
		w.Header().Set(k, tpl(v, plain))
	}
	status := m.Response.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if len(body) == 0 {
		return d, nil // 204, 304 and HEAD refuse even an empty Write
	}
	_, err := w.Write(body)
	return d, err
}

// Save writes m as a new file under mappings/ (prefix names its origin, e.g.
// "llm" or "rec") and adds it to the store, so the next identical request is
// answered from it.
func (s *Store) Save(prefix string, m *Mapping) (string, error) {
	path, err := s.write(prefix, m)
	if err != nil {
		return "", err
	}
	// Re-read rather than append: the same matcher overwrites its old file.
	return path, s.Reload()
}

// SaveAll writes many mappings, then reloads once (HAR import). A later
// mapping with the same request matcher overwrites an earlier one.
func (s *Store) SaveAll(prefix string, ms []*Mapping) ([]string, error) {
	var paths []string
	for _, m := range ms {
		p, err := s.write(prefix, m)
		if err != nil {
			s.Reload()
			return paths, err
		}
		paths = append(paths, p)
	}
	return paths, s.Reload()
}

func (s *Store) write(prefix string, m *Mapping) (string, error) {
	key, _ := json.Marshal(m.Request) // same request matcher → same file (overwrite)
	h := sha1.Sum(key)
	m.ID = hex.EncodeToString(h[:8])
	name := fmt.Sprintf("%s-%s-%s.json", prefix, slug(m.Request.Method+m.Request.URL+m.Request.URLPath), m.ID)
	path := filepath.Join(s.dir, "mappings", name)
	var buf bytes.Buffer // not json.Marshal: a committed stub keeps <, > and & readable
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return "", err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return "", err
	}
	m.file = path
	return path, nil
}

func (m *Mapping) File() string { return m.file }

// GroupFiles returns the file names (as journaled) of the stubs in m's
// group, m's own included.
func (s *Store) GroupFiles(m *Mapping) map[string]bool {
	out := map[string]bool{filepath.Base(m.file): true}
	if m.Group == "" {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, o := range s.all {
		if o.Group == m.Group {
			out[filepath.Base(o.file)] = true
		}
	}
	return out
}

// Info is a mapping as the admin API lists it.
type Info struct {
	File    string   `json:"file"` // name under mappings/, the id for Delete
	Mapping *Mapping `json:"mapping"`
}

// List returns all mappings in match order.
func (s *Store) List() []Info {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Info, len(s.all))
	for i, m := range s.all {
		out[i] = Info{File: filepath.Base(m.file), Mapping: m}
	}
	return out
}

// Delete removes mappings/<name> from disk and from the store.
func (s *Store) Delete(name string) error {
	if name != filepath.Base(name) || !strings.HasSuffix(name, ".json") {
		return fmt.Errorf("bad mapping file name %q", name)
	}
	if err := os.Remove(filepath.Join(s.dir, "mappings", name)); err != nil {
		return err
	}
	return s.Reload()
}

// requestKeys are the exact (case-sensitive) keys of a request pattern.
var requestKeys = map[string]bool{
	"method": true, "host": true, "url": true, "urlPath": true, "urlPattern": true, "urlPathPattern": true,
	"headers": true, "queryParameters": true, "bodyPatterns": true,
}

// ParseRequest reads a request pattern (the "request" part of a mapping) for
// verification. Unknown keys are an error, compared exactly: Go's JSON would
// read "urlpath" as urlPath, WireMock would not, and a real typo would leave
// an empty pattern that counts every request.
func ParseRequest(raw []byte) (Request, error) {
	var q Request
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return q, err
	}
	for k := range keys {
		if !requestKeys[k] {
			return q, fmt.Errorf("unknown key %q", k)
		}
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return q, err
	}
	return q, q.check()
}

// check reports a request pattern that can never work: a bad URL regex or
// body pattern. Header and query matchers are checked as they are read.
func (q Request) check() error {
	for name, re := range map[string]string{"urlPattern": q.URLPattern, "urlPathPattern": q.URLPathPattern} {
		if _, err := regexp.Compile(re); re != "" && err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, p := range q.BodyPatterns {
		if err := p.check(); err != nil {
			return err
		}
	}
	return nil
}

// Match reports whether r with body matches q, exactly as a stub would.
func Match(q Request, r *http.Request, body []byte) bool {
	return matches(q, r, r.URL.RequestURI(), body)
}

// validate runs the checks a mapping must pass both when it is added over
// the API and when it is read from disk.
func (m *Mapping) validate() error {
	if err := m.Request.check(); err != nil {
		return err
	}
	// net/http panics in WriteHeader outside 100..999; 0 means 200.
	if st := m.Response.Status; st != 0 && (st < 100 || st > 999) {
		return fmt.Errorf("response.status %d: want 100..999", st)
	}
	if err := checkChaos(m.Response.Chaos); err != nil {
		return err
	}
	if err := m.Response.checkTiming(); err != nil {
		return err
	}
	for _, l := range m.ServeEventListeners {
		if err := l.check(); err != nil {
			return err
		}
	}
	return nil
}

// Add validates raw as one WireMock mapping and saves it under mappings/.
func (s *Store) Add(prefix string, raw []byte) (string, error) {
	var m Mapping
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	if m.Request.Method == "" && m.Request.URL == "" && m.Request.URLPath == "" &&
		m.Request.URLPattern == "" && m.Request.URLPathPattern == "" {
		return "", fmt.Errorf("mapping needs request.method or a url matcher")
	}
	if err := m.validate(); err != nil {
		return "", err
	}
	if r := m.Response; r.Prompt != "" && (r.Body != "" || len(r.JSONBody) > 0 || r.Base64Body != "" || r.BodyFileName != "" || r.ProxyBaseURL != "") {
		return "", fmt.Errorf("response.prompt replaces the body: drop body/jsonBody/base64Body/bodyFileName/proxyBaseUrl")
	}
	if p := m.Response.ProxyBaseURL; p != "" {
		if u, err := url.Parse(p); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("response.proxyBaseUrl: want http(s)://host[/base], got %q", p)
		}
	}
	if _, err := base64.StdEncoding.DecodeString(m.Response.Base64Body); err != nil {
		return "", fmt.Errorf("response.base64Body: %w", err)
	}
	return s.Save(prefix, &m)
}

var nonWord = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func slug(s string) string {
	s = strings.Trim(nonWord.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// Dir is the mocks directory (mappings/, __files/, specs/).
func (s *Store) Dir() string { return s.dir }

// hostOf is the request's host name without the port.
func hostOf(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		return h
	}
	return r.Host
}
