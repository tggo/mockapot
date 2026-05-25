package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/stub"
)

func stubServer(t *testing.T, mappings ...string) *Server {
	t.Helper()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "mappings"), 0o755))
	for i, m := range mappings {
		must(t, os.WriteFile(filepath.Join(dir, "mappings", string(rune('a'+i))+".json"), []byte(m), 0o644))
	}
	st, err := stub.Open(dir)
	must(t, err)
	s := &Server{Stubs: st}
	s.Init(false, "")
	return s
}

func call(s *Server, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestAbsentAndDoesNotMatch(t *testing.T) {
	s := stubServer(t, `{"request": {"method": "GET", "urlPath": "/x",
	    "headers": {"Authorization": {"absent": true}, "Accept": {"doesNotMatch": "text/.*"}},
	    "queryParameters": {"debug": {"absent": true}, "page": {"doesNotMatch": "0|-.*"}}},
	  "response": {"status": 200, "body": "ok"}}`)
	cases := []struct {
		name, path string
		hdr        map[string]string
		want       int
	}{
		{"all good", "/x?page=2", map[string]string{"Accept": "application/json"}, 200},
		{"header present but must be absent", "/x?page=2", map[string]string{"Accept": "application/json", "Authorization": "Bearer t"}, 404},
		{"empty header still present", "/x?page=2", map[string]string{"Accept": "application/json", "Authorization": ""}, 404},
		{"doesNotMatch header matches", "/x?page=2", map[string]string{"Accept": "text/html"}, 404},
		{"doesNotMatch header missing", "/x?page=2", nil, 404},
		{"query must be absent", "/x?page=2&debug=1", map[string]string{"Accept": "application/json"}, 404},
		{"doesNotMatch query matches", "/x?page=0", map[string]string{"Accept": "application/json"}, 404},
		{"doesNotMatch query missing", "/x", map[string]string{"Accept": "application/json"}, 404},
	}
	for _, c := range cases {
		if got := call(s, "GET", c.path, "", c.hdr); got.Code != c.want {
			t.Errorf("%s: %d, want %d: %s", c.name, got.Code, c.want, got.Body.String())
		}
	}
	// Miss hints name the new matchers.
	body := call(s, "GET", "/x?page=0&debug=1", "", map[string]string{"Accept": "text/html", "Authorization": "Bearer t"}).Body.String()
	for _, want := range []string{"header Authorization: want absent, is present", "header Accept: want doesNotMatch text/.*", "query debug: want absent, is present", "query page: want doesNotMatch 0|-.*"} {
		if !strings.Contains(body, want) {
			t.Errorf("hint %q missing in %s", want, body)
		}
	}
}

func TestBodyDoesNotMatch(t *testing.T) {
	s := stubServer(t, `{"request": {"method": "POST", "urlPath": "/b", "bodyPatterns": [{"doesNotMatch": ".*\"test\":\\s*true.*"}]},
	  "response": {"status": 200, "body": "real"}}`)
	if c := call(s, "POST", "/b", `{"test": false}`, nil).Code; c != 200 {
		t.Errorf("non-matching body: %d", c)
	}
	if c := call(s, "POST", "/b", "{\n\"test\": true\n}", nil).Code; c != 404 {
		t.Errorf("matching (multi-line) body must miss: %d", c)
	}
}

func TestEqualToXml(t *testing.T) {
	s := stubServer(t, `{"request": {"method": "POST", "urlPath": "/soap",
	    "bodyPatterns": [{"equalToXml": "<order id=\"7\" type=\"a\"><item sku=\"A-1\">2</item><note/></order>"}]},
	  "response": {"status": 200, "body": "<ok/>"}}`)
	same := "<?xml version=\"1.0\"?>\n<order type=\"a\" id=\"7\">\n  <!-- c -->\n  <item sku=\"A-1\"> 2 </item>\n  <note></note>\n</order>"
	if c := call(s, "POST", "/soap", same, nil).Code; c != 200 {
		t.Errorf("same XML, other formatting: %d", c)
	}
	for name, body := range map[string]string{
		"other text":        `<order id="7" type="a"><item sku="A-1">3</item><note/></order>`,
		"other attribute":   `<order id="8" type="a"><item sku="A-1">2</item><note/></order>`,
		"extra element":     `<order id="7" type="a"><item sku="A-1">2</item><note/><x/></order>`,
		"children reversed": `<order id="7" type="a"><note/><item sku="A-1">2</item></order>`,
		"not XML":           `{"order": 7}`,
	} {
		if c := call(s, "POST", "/soap", body, nil).Code; c != 404 {
			t.Errorf("%s: %d, want 404", name, c)
		}
	}
}

func TestMatchesXPath(t *testing.T) {
	s := stubServer(t,
		`{"request": {"method": "POST", "urlPath": "/x", "bodyPatterns": [{"matchesXPath": "//item[@sku='A-1']"}]},
		  "response": {"status": 200, "body": "has A-1"}}`,
		`{"request": {"method": "POST", "urlPath": "/y", "bodyPatterns": [{"matchesXPath": {"expression": "/order/item/text()", "matches": "[0-9]+"}}]},
		  "response": {"status": 200, "body": "numeric qty"}}`,
		`{"request": {"method": "POST", "urlPath": "/z", "bodyPatterns": [{"matchesXPath": {"expression": "count(//item)", "equalTo": "2"}}]},
		  "response": {"status": 200, "body": "two items"}}`)
	two := `<order><item sku="A-1">2</item><item sku="B-2">x</item></order>`
	if c := call(s, "POST", "/x", two, nil).Code; c != 200 {
		t.Errorf("x: %d", c)
	}
	if c := call(s, "POST", "/x", `<order><item sku="C">1</item></order>`, nil).Code; c != 404 {
		t.Errorf("x no A-1: %d", c)
	}
	if c := call(s, "POST", "/y", two, nil).Code; c != 200 {
		t.Errorf("y: one numeric item is enough: %d", c)
	}
	if c := call(s, "POST", "/y", `<order><item>x</item></order>`, nil).Code; c != 404 {
		t.Errorf("y non-numeric: %d", c)
	}
	if c := call(s, "POST", "/z", two, nil).Code; c != 200 {
		t.Errorf("z count: %d", c)
	}
	if c := call(s, "POST", "/z", `not xml`, nil).Code; c != 404 {
		t.Errorf("z not XML: %d", c)
	}
	if b := call(s, "POST", "/x", `<order/>`, nil).Body.String(); !strings.Contains(b, `want matchesXPath`) {
		t.Errorf("hint: %s", b)
	}
}

func TestNewMatchersValidated(t *testing.T) {
	s := stubServer(t)
	for _, m := range []string{
		`{"request":{"urlPath":"/a","bodyPatterns":[{"matchesXPath":"//["}]},"response":{"status":200}}`,
		`{"request":{"urlPath":"/a","bodyPatterns":[{"equalToXml":"<a><b></a>"}]},"response":{"status":200}}`,
		`{"request":{"urlPath":"/a","bodyPatterns":[{"doesNotMatch":"("}]},"response":{"status":200}}`,
		`{"request":{"urlPath":"/a","bodyPatterns":[{"matchesXPath":{"expression":"//a","matches":"("}}]},"response":{"status":200}}`,
		`{"request":{"urlPath":"/a","bodyPatterns":[{"equalToXml":"<a/>","doesNotMatch":"x"}]},"response":{"status":200}}`,
	} {
		if rr := do(s, "POST", "/__admin/mappings", m); rr.Code != 400 {
			t.Errorf("%s: %d %s", m, rr.Code, rr.Body.String())
		}
	}
}
