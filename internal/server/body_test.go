package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func addStub(t *testing.T, s *Server, m string) {
	t.Helper()
	if w := do(s, "POST", "/__admin/mappings", m); w.Code != 201 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
}

func TestBodyPatterns(t *testing.T) {
	s := setup(t)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/graphql","bodyPatterns":[{"graphqlOperation":"GetRef"}]},
	  "response":{"jsonBody":{"data":{"repository":{"ref":null}}}}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/graphql","bodyPatterns":[{"matchesJsonPath":{"expression":"$.variables.owner","equalTo":"acme"}}]},
	  "response":{"body":"acme"}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/graphql","bodyPatterns":[{"equalToJson":{"query":"x"},"ignoreExtraElements":true}]},
	  "response":{"body":"subset"}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/search","bodyPatterns":[{"contains":"needle"},{"matches":".*hay.*"}]},
	  "response":{"body":"found"}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/exact","bodyPatterns":[{"equalToJson":"{\"b\":[1,2],\"a\":1}","ignoreArrayOrder":true}]},
	  "response":{"body":"exact"}}`)

	cases := []struct{ path, body, want string }{
		{"/api/graphql", `{"query":"query GetRef($o: String!) { repository { ref } }"}`, `{"data":{"repository":{"ref":null}}}`},
		{"/api/graphql", `{"operationName":"GetRef","query":"{ x }"}`, `{"data":{"repository":{"ref":null}}}`},
		{"/api/graphql", `{"query":"mutation Other { x }","variables":{"owner":"acme"}}`, "acme"},
		{"/api/graphql", `{"query":"x","variables":{"owner":"zzz"}}`, "subset"},
		{"/api/graphql", `{"query":"y"}`, "404"},
		{"/search", `hay with a needle`, "found"},
		{"/search", `hay only`, "404"},
		{"/exact", `{ "a": 1, "b": [2, 1] }`, "exact"},
		{"/exact", `{"a":1,"b":[2,1],"c":0}`, "404"},
		{"/exact", `not json`, "404"},
	}
	for _, c := range cases {
		w := do(s, "POST", c.path, c.body)
		got := strings.TrimSpace(w.Body.String())
		if c.want == "404" {
			if w.Code != 404 {
				t.Errorf("%s %s: want miss, got %d %s", c.path, c.body, w.Code, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s %s: got %s want %s", c.path, c.body, got, c.want)
		}
	}
}

func TestBodyPatternsRejectBroken(t *testing.T) {
	s := setup(t)
	for _, m := range []string{
		`{"request":{"method":"POST","bodyPatterns":[{"matches":"("}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{"matchesJsonPath":"name"}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{"matchesJsonPath":"$.a[?(@.b)]"}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{"equalToJson":"{not json"}]},"response":{}}`,
	} {
		if w := do(s, "POST", "/__admin/mappings", m); w.Code != 400 {
			t.Errorf("accepted %s: %d", m, w.Code)
		}
	}
}

func TestResponseTemplate(t *testing.T) {
	s := setup(t)
	addStub(t, s, `{"request":{"method":"POST","urlPathPattern":"/api/v3/orgs/[^/]+/repos"},
	  "response":{"status":201,"transformers":["response-template"],
	    "headers":{"Location":"/repos/{{request.path.3}}/{{jsonPath request.body '$.name'}}"},
	    "jsonBody":{"full_name":"{{request.path.[3]}}/{{jsonPath request.body '$.name'}}",
	      "clone_url":"http://{{request.host}}/{{request.pathSegments.[3]}}/{{jsonPath request.body '$.name'}}.git",
	      "description":"{{jsonPath request.body '$.description'}}",
	      "page":"{{request.query.page}}","id":"{{uuid}}","at":"{{now}}","bad":"{{nope}}"}}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/v3/repos/o/r/git/blobs"},
	  "response":{"status":201,"transformers":["response-template"],"jsonBody":{"sha":"{{sha1 request.body}}","c":"{{sha1 (jsonPath request.body '$.content')}}"}}}`)
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/plain"},"response":{"body":"{{request.method}} untouched"}}`)

	req := httptest.NewRequest("POST", "/api/v3/orgs/betterme-dev/repos?page=2", strings.NewReader(`{"name":"hello-static","description":"say \"hi\"\n"}`))
	req.Host = "127.0.0.1:8180"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("templated jsonBody is not JSON: %v\n%s", err, w.Body.String())
	}
	want := map[string]string{
		"full_name": "betterme-dev/hello-static", "clone_url": "http://127.0.0.1:8180/betterme-dev/hello-static.git",
		"description": "say \"hi\"\n", "page": "2", "bad": "{{nope}}",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(got["id"]) {
		t.Errorf("uuid: %q", got["id"])
	}
	if !strings.HasSuffix(got["at"], "Z") {
		t.Errorf("now: %q", got["at"])
	}
	if l := w.Header().Get("Location"); l != "/repos/betterme-dev/hello-static" {
		t.Errorf("header: %q", l)
	}

	sha := func(body string) map[string]string {
		var m map[string]string
		json.Unmarshal(do(s, "POST", "/api/v3/repos/o/r/git/blobs", body).Body.Bytes(), &m)
		return m
	}
	a, b := sha(`{"content":"one"}`), sha(`{"content":"two"}`)
	if a["sha"] == b["sha"] || len(a["sha"]) != 40 {
		t.Errorf("blob shas must differ per body: %v %v", a, b)
	}
	if a["c"] != "fe05bcdcdc4928012781a5f1a2a77cbb5398e106" { // sha1("one")
		t.Errorf("sha1 of jsonPath: %q", a["c"])
	}
	if got := do(s, "GET", "/plain", "").Body.String(); got != "{{request.method}} untouched" {
		t.Errorf("no transformer must mean no templating: %q", got)
	}
}

// Recorded (and LLM-made) stubs are pinned to the request body, so two
// different GraphQL queries do not share one saved answer.
func TestSavedStubsPinBody(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Query string }
		json.NewDecoder(r.Body).Decode(&b)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"echo": b.Query})
	}))
	defer up.Close()
	s := setup(t)
	s.Target = mustURL(t, up.URL)

	do(s, "POST", "/graphql", `{"query":"A"}`)
	do(s, "POST", "/graphql", `{"query":"B"}`)
	up.Close()
	s.Target = nil // replay offline from the saved stubs
	for q, want := range map[string]string{`{"query":"A"}`: "A", `{ "query" : "B" }`: "B"} {
		var m map[string]string
		json.Unmarshal(do(s, "POST", "/graphql", q).Body.Bytes(), &m)
		if m["echo"] != want {
			t.Errorf("replay %s: %v", q, m)
		}
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	u, err := url.Parse(s)
	must(t, err)
	return u
}

// Review of MOCKAPOT-7: three traps in body matching.
func TestBodyPatternReviewTraps(t *testing.T) {
	s := setup(t)
	// 1. matches must see across newlines (WireMock uses DOTALL).
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/m","bodyPatterns":[{"matches":".*GetRepo.*"}]},"response":{"body":"dotall"}}`)
	if got := do(s, "POST", "/m", "{\n  \"query\": \"query GetRepo {\\n x }\"\n}").Body.String(); got != "dotall" {
		t.Errorf("multiline matches: %q", got)
	}
	// 2. graphqlOperation after a comment or a fragment.
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/g","bodyPatterns":[{"graphqlOperation":"GetRepo"}]},"response":{"body":"gql"}}`)
	for _, q := range []string{
		`{"query":"# fetch the repo\nquery GetRepo { x }"}`,
		`{"query":"fragment F on Repository { name }\nquery GetRepo { ...F }"}`,
	} {
		if got := do(s, "POST", "/g", q).Body.String(); got != "gql" {
			t.Errorf("graphqlOperation for %s: %q", q, got)
		}
	}
	// 3. A typo or an empty pattern must be rejected, not match everything.
	for _, bad := range []string{
		`{"request":{"method":"POST","bodyPatterns":[{"equalsToJson":{"a":1}}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{"absent":true}]},"response":{}}`,
		`{"request":{"method":"POST","bodyPatterns":[{"contains":"a","matches":"b"}]},"response":{}}`,
	} {
		if w := do(s, "POST", "/__admin/mappings", bad); w.Code != 400 {
			t.Errorf("accepted %s: %d", bad, w.Code)
		}
	}
}
