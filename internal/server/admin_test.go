package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tggo/mockopot/internal/journal"
)

func do(s *Server, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func TestJournalRecordsEverySource(t *testing.T) {
	s := setup(t)
	do(s, "GET", "/users/1", "")
	do(s, "GET", "/v1/pets", "")
	do(s, "POST", "/nothing", `{"a":1}`)

	var list []journal.Entry
	must(t, json.Unmarshal(do(s, "GET", "/__admin/requests", "").Body.Bytes(), &list))
	if len(list) != 3 {
		t.Fatalf("want 3 entries, got %d", len(list))
	}
	miss, spec, st := list[0], list[1], list[2] // newest first
	if st.Source != "stub" || st.Mapping != "user.json" || !strings.Contains(st.RespBody, "stub user") {
		t.Fatalf("stub entry: %+v", st)
	}
	if spec.Source != "spec" || spec.Detail != "pets.yaml /pets" || spec.Status != 200 {
		t.Fatalf("spec entry: %+v", spec)
	}
	if miss.Source != "miss" || miss.Status != 404 || miss.ReqBody != `{"a":1}` {
		t.Fatalf("miss entry: %+v", miss)
	}

	var one journal.Entry
	must(t, json.Unmarshal(do(s, "GET", "/__admin/requests/1", "").Body.Bytes(), &one))
	if one.URI != "/users/1" {
		t.Fatalf("by id: %+v", one)
	}
	var f []journal.Entry
	must(t, json.Unmarshal(do(s, "GET", "/__admin/requests?source=spec", "").Body.Bytes(), &f))
	if len(f) != 1 {
		t.Fatalf("filter: %d", len(f))
	}
	// Admin calls themselves are not journaled.
	if n := len(s.Journal.List("", 100)); n != 3 {
		t.Fatalf("admin calls leaked into journal: %d", n)
	}
}

func TestMappingsAddDelete(t *testing.T) {
	s := setup(t)
	w := do(s, "POST", "/__admin/mappings", `{"request":{"method":"GET","urlPath":"/hello"},"response":{"status":201,"jsonBody":{"hi":1}}}`)
	if w.Code != 201 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	var r struct{ File string }
	must(t, json.Unmarshal(w.Body.Bytes(), &r))
	if got := do(s, "GET", "/hello", ""); got.Code != 201 {
		t.Fatalf("new stub not served: %d", got.Code)
	}
	if got := do(s, "DELETE", "/__admin/mappings/"+r.File, ""); got.Code != 200 {
		t.Fatalf("delete: %d %s", got.Code, got.Body.String())
	}
	if got := do(s, "GET", "/hello", ""); got.Code != 404 {
		t.Fatalf("deleted stub still served: %d", got.Code)
	}
	if got := do(s, "POST", "/__admin/mappings", `{"response":{"status":200}}`); got.Code != 400 {
		t.Fatalf("mapping without matcher accepted: %d", got.Code)
	}
}

func TestDeleteRejectsPathEscape(t *testing.T) {
	s := setup(t)
	if err := s.Stubs.Delete("../specs/pets.yaml"); err == nil {
		t.Fatal("path escape accepted")
	}
	if err := s.Stubs.Delete("..%2Fx.json"); err == nil {
		t.Fatal("bad name accepted")
	}
}

func TestConfigWithoutLLM(t *testing.T) {
	s := setup(t)
	if w := do(s, "PUT", "/__admin/config", `{"llm":true}`); w.Code != http.StatusConflict {
		t.Fatalf("want 409 without a key, got %d", w.Code)
	}
	if w := do(s, "PUT", "/__admin/config", `{"hint":"Stripe"}`); w.Code != 200 {
		t.Fatalf("hint: %d", w.Code)
	}
	if _, h := s.Config(); h != "Stripe" {
		t.Fatalf("hint not stored: %q", h)
	}
}

func TestUIServed(t *testing.T) {
	w := do(setup(t), "GET", "/__ui/", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<title>mockopot</title>") {
		t.Fatalf("ui: %d", w.Code)
	}
}

func TestGuide(t *testing.T) {
	s := setup(t)
	do(s, "GET", "/users/1", "")
	for _, p := range []string{"/llm.md", "/llms.md"} {
		w := do(s, "GET", p, "")
		b := w.Body.String()
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/markdown") {
			t.Fatalf("%s: %d %s", p, w.Code, w.Header().Get("Content-Type"))
		}
		for _, want := range []string{"Base URL: `http://example.com`", "B=http://example.com", "`pets.yaml`", "stub 1", "not configured"} {
			if !strings.Contains(b, want) {
				t.Fatalf("%s: missing %q", p, want)
			}
		}
	}
	if n := len(s.Journal.List("", 100)); n != 1 {
		t.Fatalf("guide leaked into journal: %d", n)
	}
}
