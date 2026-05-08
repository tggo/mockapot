package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
)

func TestMissHints(t *testing.T) {
	s := setup(t)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/v3/graphql"},"response":{"body":"gql"}}`)
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/api/graphql"},"response":{"body":"wrong method"}}`)
	addStub(t, s, `{"request":{"method":"POST","urlPath":"/api/graphql","headers":{"Authorization":{"matches":"Bearer .*"}},
	  "bodyPatterns":[{"graphqlOperation":"GetRef"}]},"response":{"body":"needs auth"}}`)

	w := do(s, "POST", "/api/graphql", `{"query":"query Other { x }"}`)
	if w.Code != 404 {
		t.Fatalf("want miss: %d %s", w.Code, w.Body.String())
	}
	var body struct{ Nearest []journal.Hint }
	must(t, json.Unmarshal(w.Body.Bytes(), &body))
	e := s.Journal.List("miss", 1)[0]
	if len(e.Hints) != 3 || len(body.Nearest) != 3 {
		t.Fatalf("hints: journal %d, response %d", len(e.Hints), len(body.Nearest))
	}
	h := e.Hints
	// /api/v3/graphql is 3 edits away and otherwise fits: it ranks first.
	if h[0].Path != "/api/v3/graphql" || h[0].Distance != 3 || len(h[0].Why) != 1 || !strings.Contains(h[0].Why[0], "path: want /api/v3/graphql") {
		t.Errorf("first: %+v", h[0])
	}
	if h[1].Method != "GET" || !strings.Contains(h[1].Why[0], "method: want GET, got POST") {
		t.Errorf("second: %+v", h[1])
	}
	why := strings.Join(h[2].Why, " | ")
	if !strings.Contains(why, "header Authorization: missing") || !strings.Contains(why, "want graphqlOperation GetRef, got Other") {
		t.Errorf("third: %s", why)
	}
	if e.Detail != "nearest: "+h[0].Stub {
		t.Errorf("detail: %q", e.Detail)
	}
}
