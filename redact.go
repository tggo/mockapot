package mockapot

// Secrets out of the cassette, as VCR libraries do it (vcrpy's
// filter_sensitive_data, Ruby VCR, go-vcr's save hooks):
//
//	Redact("<GITHUB_TOKEN>", os.Getenv("GITHUB_TOKEN"))
//
// When recording, the value becomes the placeholder everywhere in the saved
// stub: URL, request body, response headers and body (also URL-escaped).
// When replaying, requests have the value turned into the placeholder before
// matching, and answers get the value back, so the code under test sees what
// it would have seen. BeforeSave runs a function of your own on every stub
// before it is written, after the redactions.
//
// Authorization, Cookie and Set-Cookie are never saved in the first place.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tggo/mockapot/internal/stub"
)

// Recording is a stub about to be saved, for BeforeSave to change.
type Recording struct {
	Method      string
	URL         string // path and query
	RequestBody string // "" when the stub does not match on the body
	Status      int
	Header      map[string]string // response headers
	Body        string            // response body (text; binary bodies are not shown)
}

// Redact keeps value out of saved stubs, under placeholder. An empty value
// (the variable is not set, as in CI replay) does nothing.
func Redact(placeholder, value string) Option {
	return func(c *config) {
		if value != "" && placeholder != "" {
			c.redact = append(c.redact, [2]string{value, placeholder})
		}
	}
}

// BeforeSave runs fn on every recorded stub before it is written (after
// the redactions): scrub what Redact cannot know, such as a secret the
// server sent back in another form.
func BeforeSave(fn func(*Recording)) Option {
	return func(c *config) { c.beforeSave = append(c.beforeSave, fn) }
}

// BeforeLoad runs fn on every stub of the dir as a test loads it, on the
// test's copy (testdata is not changed): turn a saved answer into an error
// for one test, shift dates, fill in what a stub left out. Recording mode
// serves testdata itself, so there BeforeLoad does nothing.
func BeforeLoad(fn func(*Recording)) Option {
	return func(c *config) { c.beforeLoad = append(c.beforeLoad, fn) }
}

// BeforeResponse runs fn on every answer while replaying, after the
// placeholders got their values back. Request fields are as sent.
func BeforeResponse(fn func(*Recording)) Option {
	return func(c *config) { c.beforeResponse = append(c.beforeResponse, fn) }
}

// hide: value → placeholder, also in its URL-escaped forms.
func hide(s string, pairs [][2]string) string {
	for _, p := range pairs {
		for _, v := range []string{p[0], url.QueryEscape(p[0]), url.PathEscape(p[0])} {
			s = strings.ReplaceAll(s, v, p[1])
		}
	}
	return s
}

// reveal: placeholder → value.
func reveal(s string, pairs [][2]string) string {
	for _, p := range pairs {
		s = strings.ReplaceAll(s, p[1], p[0])
	}
	return s
}

// saveHook applies the redactions and hooks to a stub the recorder made.
func (c *config) saveHook(m *stub.Mapping) {
	m.Name = hide(m.Name, c.redact)
	editStub(m, func(rec *Recording) {
		rec.URL, rec.RequestBody, rec.Body = hide(rec.URL, c.redact), hide(rec.RequestBody, c.redact), hide(rec.Body, c.redact)
		for k, v := range rec.Header {
			rec.Header[k] = hide(v, c.redact)
		}
		for _, fn := range c.beforeSave {
			fn(rec)
		}
	})
}

// editStub shows a stub to fn as a Recording and writes the changes back.
func editStub(m *stub.Mapping, fn func(*Recording)) {
	if m.Response.Headers == nil {
		m.Response.Headers = map[string]string{}
	}
	rec := &Recording{Method: m.Request.Method, URL: m.Request.URL, Status: m.Response.Status, Header: m.Response.Headers, Body: m.Response.Body}
	isJSON := len(m.Response.JSONBody) > 0
	if isJSON {
		rec.Body = string(m.Response.JSONBody)
	}
	var reqJSON bool
	if len(m.Request.BodyPatterns) == 1 {
		bp := m.Request.BodyPatterns[0]
		if reqJSON = len(bp.EqualToJSON) > 0; reqJSON {
			rec.RequestBody = string(bp.EqualToJSON)
		} else if bp.EqualTo != nil {
			rec.RequestBody = *bp.EqualTo
		}
	}
	fn(rec)
	m.Request.Method, m.Request.URL, m.Response.Status, m.Response.Headers = rec.Method, rec.URL, rec.Status, rec.Header
	switch {
	case isJSON && json.Valid([]byte(rec.Body)):
		m.Response.JSONBody, m.Response.Body = json.RawMessage(rec.Body), ""
	case isJSON || m.Response.Base64Body == "":
		m.Response.JSONBody, m.Response.Body = nil, rec.Body
	}
	switch {
	case rec.RequestBody == "":
		m.Request.BodyPatterns = nil
	case reqJSON && json.Valid([]byte(rec.RequestBody)):
		m.Request.BodyPatterns = []stub.BodyPattern{{EqualToJSON: json.RawMessage(rec.RequestBody)}}
	default:
		b := rec.RequestBody
		m.Request.BodyPatterns = []stub.BodyPattern{{EqualTo: &b}}
	}
}

// replay wraps the server: the request carries placeholders like the saved
// stubs, the answer carries the values again.
func replay(h http.Handler, pairs [][2]string, hooks []func(*Recording)) http.Handler {
	if len(pairs) == 0 && len(hooks) == 0 {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(hide(string(body), pairs)))
		r.ContentLength = -1
		r.Header.Del("Content-Length")
		r.URL.RawQuery = hide(r.URL.RawQuery, pairs)
		r.URL.Path = hide(r.URL.Path, pairs)
		r.URL.RawPath = ""
		r.RequestURI = r.URL.RequestURI()
		for _, vs := range r.Header {
			for i := range vs {
				vs[i] = hide(vs[i], pairs)
			}
		}
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, r)
		rec := &Recording{Method: r.Method, URL: reveal(r.URL.RequestURI(), pairs), RequestBody: string(body),
			Status: rw.Code, Header: map[string]string{}, Body: reveal(rw.Body.String(), pairs)}
		for k, vs := range rw.Header() {
			rec.Header[k] = reveal(strings.Join(vs, ", "), pairs)
		}
		for _, fn := range hooks {
			fn(rec)
		}
		out := []byte(rec.Body)
		for k, v := range rec.Header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(rec.Status)
		io.Copy(w, bytes.NewReader(out))
	})
}

// loadHooks rewrites the stub files of the test's copy of the dir.
func loadHooks(dir string, hooks []func(*Recording)) error {
	if len(hooks) == 0 {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "mappings", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var m stub.Mapping
		if err := json.Unmarshal(b, &m); err != nil {
			continue // not one stub (a file of several): stub.Open reports it
		}
		editStub(&m, func(rec *Recording) {
			for _, fn := range hooks {
				fn(rec)
			}
		})
		out, _ := json.MarshalIndent(&m, "", "  ")
		if err := os.WriteFile(f, out, 0o644); err != nil {
			return err
		}
	}
	return nil
}
