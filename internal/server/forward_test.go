package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/stub"
)

// upstreamEcho answers with what it received.
func upstreamEcho(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		writeJSON(w, 200, map[string]any{
			"uri": r.URL.RequestURI(), "host": r.Host, "body": string(b),
			"auth": r.Header.Get("Authorization"), "added": r.Header.Get("X-Added"), "cookie": r.Header.Get("Cookie"),
		})
	}))
	t.Cleanup(up.Close)
	return up
}

func forwardServer(t *testing.T, upURL string) *Server {
	t.Helper()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "mappings"), 0o755))
	// Specific stub above a low-priority catch-all proxy.
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "one.json"), []byte(`{
	  "priority": 1, "request": {"method": "GET", "urlPath": "/api/users/1"},
	  "response": {"status": 200, "body": "mocked"}}`), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "rest.json"), []byte(`{
	  "priority": 10, "request": {"urlPathPattern": "/api/.*"},
	  "response": {"proxyBaseUrl": "`+upURL+`/base",
	    "additionalProxyRequestHeaders": {"Authorization": "Bearer real-token", "X-Added": "yes"},
	    "removeProxyRequestHeaders": ["Cookie"]}}`), 0o644))
	st, err := stub.Open(dir)
	must(t, err)
	s := &Server{Stubs: st}
	s.Init(false, "")
	return s
}

func TestProxyBaseURL(t *testing.T) {
	up := upstreamEcho(t)
	s := forwardServer(t, up.URL)

	if rr := do(s, "GET", "/api/users/1", ""); rr.Body.String() != "mocked" {
		t.Fatalf("specific stub must win: %s", rr.Body.String())
	}

	r := httptest.NewRequest("POST", "/api/orders/7?expand=items&x=1", strings.NewReader(`{"a":1}`))
	r.Header.Set("Cookie", "session=abc")
	r.Header.Set("Authorization", "Bearer fake")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var got map[string]string
	must(t, json.Unmarshal(w.Body.Bytes(), &got))
	want := map[string]string{
		"uri": "/base/api/orders/7?expand=items&x=1", "host": strings.TrimPrefix(up.URL, "http://"),
		"body": `{"a":1}`, "auth": "Bearer real-token", "added": "yes", "cookie": "",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}

	e := s.Journal.List("", 1)[0]
	if e.Source != "proxy" || e.Mapping != "rest.json" || e.Detail != up.URL+"/base/api/orders/7?expand=items&x=1" {
		t.Fatalf("journal: %s %s %s", e.Source, e.Mapping, e.Detail)
	}
	if h := e.ReqHeaders["Authorization"]; len(h) != 1 || h[0] != "Bearer [redacted]" {
		t.Fatalf("credential not redacted: %v", h)
	}
	files, _ := filepath.Glob(filepath.Join(s.Stubs.Dir(), "mappings", "*.json"))
	if len(files) != 2 {
		t.Fatalf("a proxied answer must not be saved: %v", files)
	}
}

func TestProxyBaseURLDown(t *testing.T) {
	s := forwardServer(t, "http://127.0.0.1:1")
	rr := do(s, "GET", "/api/x", "")
	if rr.Code != 502 || s.Journal.List("", 1)[0].Source != "error" {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}

func TestProxyBaseURLValidated(t *testing.T) {
	s := forwardServer(t, "http://127.0.0.1:1")
	rr := do(s, "POST", "/__admin/mappings", `{"request":{"urlPath":"/x"},"response":{"proxyBaseUrl":"api.example.com"}}`)
	if rr.Code != 400 || !strings.Contains(rr.Body.String(), "proxyBaseUrl") {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}
