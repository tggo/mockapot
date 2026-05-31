package stub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// presetMappings are the shipped preset files: realistic seeds.
func presetMappings(t testing.TB) [][]byte {
	t.Helper()
	files, _ := filepath.Glob("../preset/*/mappings/*.json")
	var out [][]byte
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		t.Fatal("no preset mappings found: seed corpus would be empty")
	}
	return out
}

// request builds an *http.Request without the panics of httptest.NewRequest.
func request(method, target, host, body string, hdr map[string]string) (*http.Request, bool) {
	u, err := url.ParseRequestURI(target)
	if err != nil || method == "" || strings.ContainsAny(method, " \r\n") {
		return nil, false
	}
	r := &http.Request{Method: method, URL: u, Host: host, Header: http.Header{}}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r, true
}

// FuzzTemplate: rendering any template against any request never panics,
// text without "{{" comes back unchanged, and a JSON body whose templates sit
// inside strings stays valid JSON whatever the request carries.
func FuzzTemplate(f *testing.F) {
	for _, s := range []string{
		"hello", "{{request.method}} {{request.url}} {{request.path}}",
		"{{request.path.1}} {{request.path.[1]}} {{request.pathSegments.[1]}}",
		"{{request.query.page}} {{request.headers.X-Request-Id}} {{request.body}}",
		"{{jsonPath request.body '$.name'}}", "{{jsonPath request.body '$.list[*].id'}}",
		"{{sha1 request.body}}", "{{sha1 (jsonPath request.body '$.content')}}",
		"{{regexExtract request.path 'git/refs/(.+)$'}}", "{{regexExtract request.path '('}}",
		"{{uuid}} {{now}}", "{{{request.body}}}", "{{", "}}", "{{}}", "{{ }}", "{{'", "{{(((}}", "{{sha1 (}}",
		`{{jsonPath request.body "$..a"}}`, "{{request.path.-1}}", "{{request.path.99999999999999999999}}",
	} {
		f.Add(s, `{"name":"n","list":[{"id":1},{"id":2}],"content":"c"}`, "/repos/o/r/git/refs/heads/x?page=2", "id-1")
	}
	f.Fuzz(func(t *testing.T, tmpl, body, target, hdr string) {
		r, ok := request("POST", target, "example.com", body, map[string]string{"X-Request-Id": hdr})
		if !ok {
			t.Skip()
		}
		c := &tctx{r: r, body: []byte(body)}
		plain := c.render(tmpl, noEscape)
		c.render(tmpl, jsonEscape)
		if !strings.Contains(tmpl, "{{") && plain != tmpl {
			t.Fatalf("no placeholder, yet %q became %q", tmpl, plain)
		}
		for _, fixed := range []string{
			`{"body":"{{request.body}}","q":"{{request.query.page}}","h":"{{request.headers.X-Request-Id}}","u":"{{request.url}}"}`,
			`{"s":"{{jsonPath request.body '$.name'}}","x":"{{sha1 request.body}}","p":"{{request.path.1}}"}`,
			`{"r":"{{regexExtract request.path '(.+)$'}}","list":["{{request.method}}","{{request.host}}"]}`,
		} {
			out := c.render(fixed, jsonEscape)
			if !json.Valid([]byte(out)) {
				t.Fatalf("templated JSON turned invalid: %s\nrequest url=%q body=%q header=%q", out, target, body, hdr)
			}
		}
	})
}

// FuzzMapping: a mapping file of any bytes never panics the loader or the
// matcher, and serving a validated mapping never panics. What the API accepts (Add) must load again from disk (Open), and
// a validated mapping can be matched against any request.
func FuzzMapping(f *testing.F) {
	for _, m := range presetMappings(f) {
		f.Add(m, "POST", "/contacts/search?x=1", `{"query":{"field":"email","value":"a@b.c"}}`)
	}
	for _, s := range []string{
		`{"request":{"method":"GET","urlPattern":"/a/.*"},"response":{"status":200}}`,
		`{"request":{"method":"GET","url":"/a"},"response":{"status":1000}}`,
		`{"request":{"urlPathPattern":"/a/[0-9]+","queryParameters":{"q":{"matches":"x+"}},"headers":{"X":{"absent":true}}},"response":{"status":201}}`,
		`{"request":{"method":"POST","url":"/a","bodyPatterns":[{"equalToJson":"{\"a\":1}","ignoreExtraElements":true}]},"response":{"status":200}}`,
		`{"request":{"method":"POST","url":"/a","bodyPatterns":[{"equalToXml":"<a><b>1</b></a>"},{"matchesXPath":{"expression":"//b","equalTo":"1"}}]},"response":{"status":200}}`,
		`{"request":{"method":"POST","url":"/a","bodyPatterns":[{"matchesJsonPath":{"expression":"$.a[0]","contains":"x"}},{"graphqlOperation":"GetRepo"},{"doesNotMatch":"a(b"}]},"response":{"status":200}}`,
		`{"mappings":[{"request":{"method":"GET","url":"/x"},"response":{"status":200,"chaos":[{"rate":0.5,"status":503}]}}]}`,
		`{"request":{"method":"GET","url":"/x"},"response":{"status":200,"base64Body":"aGk=","fault":"EMPTY_RESPONSE","delayDistribution":{"type":"lognormal","median":40,"sigma":0.5}}}`,
		`{"request":{"method":"GET","url":"/x"},"response":{"fixedDelayMilliseconds":-5,"proxyBaseUrl":"http://x"},"serveEventListeners":[{"name":"webhook","parameters":{"method":"POST","url":"http://h/"}}]}`,
	} {
		f.Add([]byte(s), "GET", "/a/1?q=xx", `{"a":1}`)
	}
	f.Fuzz(func(t *testing.T, raw []byte, method, target, body string) {
		r, ok := request(method, target, "example.com", body, map[string]string{"X": "1"})
		var m Mapping
		if json.Unmarshal(raw, &m) == nil && m.validate() == nil && ok {
			_ = matches(m.Request, r, r.URL.RequestURI(), []byte(body))
			_ = Match(m.Request, r, []byte(body))
			m.Webhooks(r, []byte(body))
			st := &Store{dir: t.TempDir()}
			st.SetLatency(0) // no sleeping on fixedDelayMilliseconds
			st.Write(httptest.NewRecorder(), r, []byte(body), &m)
		}

		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "mappings"), 0o755); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add("fz", raw); err != nil {
			return // rejected: fine
		}
		s2, err := Open(dir)
		if err != nil {
			t.Fatalf("Add accepted a mapping that Open then rejects: %v\n%s", err, raw)
		}
		if s2.Len() != s.Len() {
			t.Fatalf("reload has %d mappings, store %d", s2.Len(), s.Len())
		}
		if ok {
			s2.Find(r, []byte(body))
		}
	})
}

// FuzzMatcher: the value matchers (regex included) never panic on any value.
func FuzzMatcher(f *testing.F) {
	for _, s := range []string{
		`{"equalTo":"a"}`, `{"contains":"a"}`, `{"matches":"a+b?"}`, `{"doesNotMatch":"^x"}`, `{"absent":true}`,
		`{"matches":"("}`, `{"equalTo":"a","contains":"b"}`, `{"matches":"(?i)A|B*"}`, `{}`, `[]`, `null`,
	} {
		f.Add(s, "aab", true)
	}
	f.Fuzz(func(t *testing.T, raw, v string, present bool) {
		var m Matcher
		if json.Unmarshal([]byte(raw), &m) != nil {
			return
		}
		m.ok(v)
		m.okValue(v, present)
		m.describe()
		if m.Matches != nil {
			if _, err := compile(*m.Matches); err != nil && fullMatch(*m.Matches, v) {
				t.Fatalf("invalid regex %q matched", *m.Matches)
			}
		}
	})
}

// FuzzParseLatency: parse(format(x)) is x, and the parsed factor is in range.
func FuzzParseLatency(f *testing.F) {
	for _, s := range []string{"off", "real", "", "x3", "x0.5", "x1000", "x1001", "x0", "x-1", "3", "xx", "x1e2", "xNaN", "xInf", "x0x1p3"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseLatency(s)
		if err != nil {
			return
		}
		if v < 0 || v > 1000 {
			t.Fatalf("%q parsed to %v, out of [0, 1000]", s, v)
		}
		back, err := ParseLatency(LatencyName(v))
		if err != nil || back != v {
			t.Fatalf("%q → %v → %q → %v, %v", s, v, LatencyName(v), back, err)
		}
	})
}

// FuzzParseChaos: same round trip for -chaos.
func FuzzParseChaos(f *testing.F) {
	for _, s := range []string{"off", "on", "", "x3", "x0.5", "x1000", "x1001", "x0", "x-1", "real", "xx", "x1e2", "xNaN", "xInf"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParseChaos(s)
		if err != nil {
			return
		}
		if v < 0 || v > 1000 {
			t.Fatalf("%q parsed to %v, out of [0, 1000]", s, v)
		}
		back, err := ParseChaos(ChaosName(v))
		if err != nil || back != v {
			t.Fatalf("%q → %v → %q → %v, %v", s, v, ChaosName(v), back, err)
		}
	})
}

// FuzzBodyPattern: body patterns (JSON equality, JSON path, XML, XPath,
// GraphQL) never panic on any body, valid pattern or not.
func FuzzBodyPattern(f *testing.F) {
	pats := []string{
		`{"equalToJson":{"a":[1,2],"b":{"c":null}},"ignoreExtraElements":true,"ignoreArrayOrder":true}`,
		`{"equalToJson":"{\"a\":1}"}`, `{"matchesJsonPath":"$.a.b[0]"}`, `{"matchesJsonPath":{"expression":"$..id","matches":"[0-9]+"}}`,
		`{"equalToXml":"<a x=\"1\"><b>t</b></a>"}`, `{"matchesXPath":"//b"}`, `{"matchesXPath":{"expression":"count(//b)","equalTo":"1"}}`,
		`{"graphqlOperation":"GetRepo"}`, `{"matches":"(?s).*a.*"}`, `{"doesNotMatch":"x"}`,
	}
	bodies := []string{
		`{"a":[1,2],"b":{"c":null},"id":12}`, `<a x="1"><b>t</b></a>`, `{"operationName":"GetRepo","query":"query GetRepo { r }"}`,
		`query Foo($a: Int) { x }`, ``, `<`, `<a><b></a>`, `[[[[]]]]`,
	}
	for _, p := range pats {
		for _, b := range bodies {
			f.Add(p, b)
		}
	}
	f.Fuzz(func(t *testing.T, pat, body string) {
		var p BodyPattern
		if json.Unmarshal([]byte(pat), &p) != nil {
			return
		}
		_ = p.check()
		p.ok([]byte(body))
		p.describe([]byte(body))
	})
}
