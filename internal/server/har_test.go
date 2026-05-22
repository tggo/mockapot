package server

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/stub"
)

func emptyServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "mappings"), 0o755))
	st, err := stub.Open(dir)
	must(t, err)
	s := &Server{Stubs: st}
	s.Init(false, "")
	return s
}

type importResult struct {
	Imported int
	Files    []string
	Skipped  []harSkip
}

func importFile(t *testing.T, s *Server, name, query string) importResult {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	must(t, err)
	rr := do(s, "POST", "/__admin/import/har"+query, string(raw))
	if rr.Code != 200 {
		t.Fatalf("import %s: %d %s", name, rr.Code, rr.Body.String())
	}
	var out importResult
	must(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out
}

// A HAR saved by mitmproxy 12.3.1 from real traffic (IPs replaced).
func TestImportMitmproxyHAR(t *testing.T) {
	s := emptyServer(t)
	res := importFile(t, s, "mitmproxy.har", "")
	if res.Imported != 4 || len(res.Skipped) != 0 {
		t.Fatalf("%+v", res)
	}
	if rr := do(s, "GET", "/get?a=1", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"a":"1"`) {
		t.Fatalf("get: %d %s", rr.Code, rr.Body.String())
	}
	// The POST stub pins the body it was recorded with.
	if rr := do(s, "POST", "/post", `{"amount":100}`); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"amount":100`) {
		t.Fatalf("post: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/post", `{"amount":5}`); rr.Code != 404 {
		t.Fatalf("other body must miss: %d", rr.Code)
	}
	rr := do(s, "GET", "/image/png", "")
	if rr.Code != 200 || rr.Header().Get("Content-Type") != "image/png" || !bytes.HasPrefix(rr.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("png: %d %q %q", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Bytes()[:min(8, rr.Body.Len())])
	}
}

// Chrome DevTools "Save all as HAR": extra _fields, HTTP/2 pseudo headers,
// content-encoding of an already decoded body, a body Chrome did not keep,
// a blocked request and a data: URL.
func TestImportChromeHAR(t *testing.T) {
	s := emptyServer(t)
	res := importFile(t, s, "chrome.har", "?host=true")
	if res.Imported != 2 || len(res.Skipped) != 3 {
		t.Fatalf("%+v", res)
	}
	why := map[string]string{}
	for _, k := range res.Skipped {
		why[k.URL] = k.Why
	}
	if !strings.Contains(why["https://cdn.example.com/app.js"], "not saved") || !strings.Contains(why["https://ads.example.net/track"], "no response") {
		t.Fatalf("reasons: %v", why)
	}
	// host=true: the stub answers only api.example.com.
	r := httptest.NewRequest("POST", "https://api.example.com/v1/orders?draft=1", strings.NewReader(`{"quantity":2,"sku":"A-1"}`))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 201 || w.Body.String() != `{"id":"ord_1","status":"open"}` || w.Header().Get("Content-Encoding") != "" {
		t.Fatalf("order: %d %s %v", w.Code, w.Body.String(), w.Header())
	}
	if rr := do(s, "POST", "/v1/orders?draft=1", `{"sku":"A-1","quantity":2}`); rr.Code != 404 {
		t.Fatalf("pinned to host, but localhost got %d", rr.Code)
	}
}

func TestImportRejectsNonHAR(t *testing.T) {
	s := emptyServer(t)
	for _, body := range []string{`not json`, `{"foo":1}`} {
		if rr := do(s, "POST", "/__admin/import/har", body); rr.Code != 400 {
			t.Errorf("%s: %d", body, rr.Code)
		}
	}
}

// Export, then import into an empty dir: the same requests get the same answers.
func TestHARRoundTrip(t *testing.T) {
	a := emptyServer(t)
	importFile(t, a, "mitmproxy.har", "")
	calls := []struct{ method, path, body string }{
		{"GET", "/get?a=1", ""}, {"POST", "/post", `{"amount":100}`}, {"GET", "/image/png", ""}, {"GET", "/", ""},
	}
	want := map[string]string{}
	for _, c := range calls {
		want[c.method+c.path] = do(a, c.method, c.path, c.body).Body.String()
	}
	exp := do(a, "GET", "/__admin/requests.har", "")
	if exp.Code != 200 || !strings.Contains(exp.Body.String(), `"version": "1.2"`) {
		t.Fatalf("export: %d %.200s", exp.Code, exp.Body.String())
	}

	b := emptyServer(t)
	rr := do(b, "POST", "/__admin/import/har", exp.Body.String())
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"imported": 4`) {
		t.Fatalf("re-import: %d %s", rr.Code, rr.Body.String())
	}
	for _, c := range calls {
		got := do(b, c.method, c.path, c.body)
		if got.Code != 200 || got.Body.String() != want[c.method+c.path] {
			t.Errorf("%s %s: %d, body differs", c.method, c.path, got.Code)
		}
	}
}
