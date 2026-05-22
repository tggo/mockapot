package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func doHdr(s *Server, method, path string, hdr map[string]string) {
	r := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	s.ServeHTTP(httptest.NewRecorder(), r)
}

func count(t *testing.T, s *Server, pattern string) (int, int) {
	t.Helper()
	rr := do(s, "POST", "/__admin/requests/count", pattern)
	if rr.Code != 200 {
		t.Fatalf("count %s: %d %s", pattern, rr.Code, rr.Body.String())
	}
	var out struct{ Count, Scanned int }
	must(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out.Count, out.Scanned
}

func TestVerifyCount(t *testing.T) {
	s := setup(t)
	if n, scanned := count(t, s, `{"method":"POST","urlPath":"/v1/charges"}`); n != 0 || scanned != 0 {
		t.Fatalf("empty journal: %d of %d", n, scanned)
	}
	do(s, "POST", "/v1/charges", `{"amount":100}`)
	do(s, "POST", "/v1/charges", `{"amount":100,"currency":"usd"}`)
	do(s, "POST", "/v1/charges", `{"amount":200}`)
	do(s, "GET", "/v1/charges", "")
	do(s, "GET", "/users/1", "")

	cases := []struct {
		pattern string
		want    int
	}{
		{`{"method":"POST","urlPath":"/v1/charges","bodyPatterns":[{"matchesJsonPath":{"expression":"$.amount","equalTo":"100"}}]}`, 2},
		{`{"method":"POST","urlPath":"/v1/charges"}`, 3},
		{`{"urlPath":"/v1/charges"}`, 4},
		{`{"method":"GET","urlPathPattern":"/users/\\d+"}`, 1},
		{`{"bodyPatterns":[{"contains":"usd"}]}`, 1},
		{`{"headers":{"X-Test":{"equalTo":"yes"}}}`, 0},
		{``, 5}, // no pattern: everything
	}
	for _, c := range cases {
		if n, scanned := count(t, s, c.pattern); n != c.want || scanned != 5 {
			t.Errorf("%s: count %d (scanned %d), want %d", c.pattern, n, scanned, c.want)
		}
	}
}

func TestVerifyHeaderAndFind(t *testing.T) {
	s := setup(t)
	do(s, "GET", "/users/1", "")
	doHdr(s, "GET", "/users/1", map[string]string{"X-Test": "yes"})
	if n, _ := count(t, s, `{"headers":{"X-Test":{"equalTo":"yes"}}}`); n != 1 {
		t.Fatalf("header count %d", n)
	}
	rr := do(s, "POST", "/__admin/requests/find", `{"headers":{"X-Test":{"equalTo":"yes"}}}`)
	var out struct {
		Requests []struct {
			URI        string
			ReqHeaders map[string][]string
		}
	}
	must(t, json.Unmarshal(rr.Body.Bytes(), &out))
	if len(out.Requests) != 1 || out.Requests[0].URI != "/users/1" {
		t.Fatalf("find: %s", rr.Body.String())
	}
}

func TestVerifyUnmatched(t *testing.T) {
	s := setup(t)
	do(s, "GET", "/users/1", "")      // stub
	do(s, "GET", "/nothing/here", "") // miss
	rr := do(s, "GET", "/__admin/requests/unmatched", "")
	if rr.Code != 200 || strings.Count(rr.Body.String(), `"uri"`) != 1 || !strings.Contains(rr.Body.String(), "/nothing/here") {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}

// A typo must be an error, not a pattern that counts every request.
func TestVerifyRejectsUnknownKey(t *testing.T) {
	s := setup(t)
	for _, p := range []string{`{"urlpath":"/x"}`, `{"bodyPatterns":[{"equalsToJson":{}}]}`, `{"bodyPatterns":[{"matches":"("}]}`} {
		if rr := do(s, "POST", "/__admin/requests/count", p); rr.Code != 400 {
			t.Errorf("%s: %d %s", p, rr.Code, rr.Body.String())
		}
	}
}
