package server

import (
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/stub"
)

// benchServer loads n plain stubs (GET /items/<i>) plus a few special ones
// placed after them, so a hit on a special stub scans the whole list.
func benchServer(b *testing.B, n int) *Server {
	b.Helper()
	dir := b.TempDir()
	m := filepath.Join(dir, "mappings")
	if err := os.MkdirAll(m, 0o755); err != nil {
		b.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(m, name), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for i := range n {
		write(fmt.Sprintf("a%05d.json", i), fmt.Sprintf(`{"request":{"method":"GET","urlPath":"/items/%d"},"response":{"status":200,"jsonBody":{"id":%d,"name":"item"}}}`, i, i))
	}
	write("z1-json.json", `{"request":{"method":"POST","urlPath":"/orders","bodyPatterns":[{"equalToJson":{"sku":"A1","qty":2},"ignoreExtraElements":true}]},"response":{"status":201,"jsonBody":{"ok":true}}}`)
	write("z2-jsonpath.json", `{"request":{"method":"POST","urlPath":"/pay","bodyPatterns":[{"matchesJsonPath":{"expression":"$.amount","equalTo":"100"}}]},"response":{"status":200,"body":"paid"}}`)
	write("z3-template.json", `{"request":{"method":"GET","urlPathPattern":"/users/[0-9]+"},"response":{"status":200,"body":"{\"id\":\"{{request.path.1}}\",\"q\":\"{{request.query.x}}\"}","transformers":["response-template"]}}`)
	st, err := stub.Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	s := &Server{Stubs: st}
	s.Init(false, "")
	return s
}

func BenchmarkServe(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	for _, n := range []int{10, 200, 1000} {
		s := benchServer(b, n)
		cases := []struct{ name, method, path, body string }{
			{"hit-first", "GET", "/items/0", ""},
			{"hit-last", "GET", fmt.Sprintf("/items/%d", n-1), ""},
			{"equalToJson", "POST", "/orders", `{"sku":"A1","qty":2,"note":"x"}`},
			{"jsonPath", "POST", "/pay", `{"amount":100}`},
			{"template", "GET", "/users/42?x=1", ""},
			{"miss", "GET", "/nothing/here", ""},
		}
		for _, c := range cases {
			b.Run(fmt.Sprintf("stubs=%d/%s", n, c.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var body io.Reader
					if c.body != "" {
						body = strings.NewReader(c.body)
					}
					r := httptest.NewRequest(c.method, c.path, body)
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					if w.Code >= 500 {
						b.Fatalf("%s: %d", c.name, w.Code)
					}
				}
			})
		}
	}
}

// Regex stubs: every urlPathPattern / matches is checked on each request.
func BenchmarkServeRegexStubs(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	for _, n := range []int{10, 200, 1000} {
		dir := b.TempDir()
		m := filepath.Join(dir, "mappings")
		os.MkdirAll(m, 0o755)
		for i := range n {
			os.WriteFile(filepath.Join(m, fmt.Sprintf("r%05d.json", i)), []byte(fmt.Sprintf(
				`{"request":{"method":"GET","urlPathPattern":"/r%d/[a-z0-9-]+"},"response":{"status":200,"body":"ok"}}`, i)), 0o644)
		}
		st, err := stub.Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		s := &Server{Stubs: st}
		s.Init(false, "")
		b.Run(fmt.Sprintf("stubs=%d/hit-last", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/r%d/abc-1", n-1), nil))
				if w.Code != 200 {
					b.Fatal(w.Code)
				}
			}
		})
	}
}
