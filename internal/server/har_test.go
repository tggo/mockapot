package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Response headers survive the import (redirects, pagination, caching, CORS,
// custom API headers); hop-by-hop, encoding, length, Date, HTTP/2 pseudo
// headers and Set-Cookie do not.
func TestImportKeepsResponseHeaders(t *testing.T) {
	s := emptyServer(t)
	har := `{"log":{"version":"1.2","creator":{"name":"x","version":"1"},"entries":[
	 {"request":{"method":"GET","url":"https://api.example.com/old","headers":[]},
	  "response":{"status":302,"headers":[{"name":"location","value":"/new"},{"name":":status","value":"302"}],"content":{"size":0,"mimeType":""}}},
	 {"request":{"method":"GET","url":"https://api.example.com/items?page=1","headers":[]},
	  "response":{"status":200,"headers":[
	    {"name":"content-type","value":"application/json"},
	    {"name":"link","value":"<https://api.example.com/items?page=2>; rel=\"next\""},
	    {"name":"etag","value":"W/\"abc\""},{"name":"cache-control","value":"max-age=60"},
	    {"name":"access-control-allow-origin","value":"*"},{"name":"x-ratelimit-remaining","value":"4999"},
	    {"name":"content-encoding","value":"gzip"},{"name":"content-length","value":"9"},
	    {"name":"transfer-encoding","value":"chunked"},{"name":"connection","value":"keep-alive"},
	    {"name":"date","value":"Tue, 12 May 2026 10:00:00 GMT"},{"name":"set-cookie","value":"session=secret"}],
	   "content":{"size":9,"mimeType":"application/json","text":"[{\"id\":1}]"}}}]}}`
	rr := do(s, "POST", "/__admin/import/har", har)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"imported": 2`) {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	red := do(s, "GET", "/old", "")
	if red.Code != 302 || red.Header().Get("Location") != "/new" {
		t.Fatalf("redirect: %d %v", red.Code, red.Header())
	}
	page := do(s, "GET", "/items?page=1", "")
	h := page.Header()
	for k, v := range map[string]string{
		"Link": `<https://api.example.com/items?page=2>; rel="next"`, "Etag": `W/"abc"`, "Cache-Control": "max-age=60",
		"Access-Control-Allow-Origin": "*", "X-Ratelimit-Remaining": "4999", "Content-Type": "application/json",
	} {
		if h.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, h.Get(k), v)
		}
	}
	for _, k := range []string{"Content-Encoding", "Transfer-Encoding", "Connection", "Date", "Set-Cookie", ":status"} {
		if h.Get(k) != "" || len(h[k]) > 0 {
			t.Errorf("%s must be dropped, got %q", k, h.Get(k))
		}
	}
	if page.Body.String() != `[{"id":1}]` {
		t.Errorf("body %q", page.Body.String())
	}
}

// A browser HAR easily has hundreds of calls: one reload, not one per call.
func TestImportLargeHAR(t *testing.T) {
	s := emptyServer(t)
	var b strings.Builder
	b.WriteString(`{"log":{"version":"1.2","creator":{"name":"x","version":"1"},"entries":[`)
	for i := range 500 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"request":{"method":"GET","url":"https://api.example.com/items/%d","headers":[]},"response":{"status":200,"headers":[],"content":{"size":2,"mimeType":"application/json","text":"{}"}}}`, i)
	}
	b.WriteString(`]}}`)
	start := time.Now()
	rr := do(s, "POST", "/__admin/import/har", b.String())
	took := time.Since(start)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"imported": 500`) {
		t.Fatalf("%d %.200s", rr.Code, rr.Body.String())
	}
	if s.Stubs.Len() != 500 || do(s, "GET", "/items/499", "").Code != 200 {
		t.Fatalf("stubs %d", s.Stubs.Len())
	}
	t.Logf("500 calls imported in %v", took)
	if took > 3*time.Second {
		t.Fatalf("import of 500 calls took %v", took)
	}
}
