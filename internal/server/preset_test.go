package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/resource"
	"github.com/tggo/mockapot/internal/stub"
)

// The Backstage "new service" sequence against a fresh -preset github dir
// (without the spec download).
func TestPresetGithub(t *testing.T) {
	dir := t.TempDir()
	wrote, err := preset.Apply("github", dir, false)
	must(t, err)
	if len(wrote) != 8 {
		t.Fatalf("wrote %d files: %v", len(wrote), wrote)
	}
	again, _ := preset.Apply("github", dir, false)
	if len(again) != 0 {
		t.Fatalf("second apply must not overwrite: %v", again)
	}
	stubs, err := stub.Open(dir)
	must(t, err)
	res, err := resource.Open(dir)
	must(t, err)
	jr, _ := journal.New(100, "")
	s := &Server{Stubs: stubs, Res: res, Journal: jr}
	s.Init(false, "")

	get := func(method, path, body string, want int) map[string]any {
		t.Helper()
		w := do(s, method, path, body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}
	get("GET", "/api/v3/repos/acme/svc", "", 404)
	repo := get("POST", "/api/v3/orgs/acme/repos", `{"name":"svc"}`, 201)
	if repo["full_name"] != "acme/svc" || repo["clone_url"] != "http://example.com/acme/svc.git" ||
		repo["permissions"].(map[string]any)["admin"] != true {
		t.Fatalf("repo: %v", repo)
	}
	get("POST", "/api/v3/orgs/acme/repos", `{"name":"svc"}`, 422)
	get("GET", "/api/v3/repos/acme/svc", "", 200)
	a := get("POST", "/api/v3/repos/acme/svc/git/blobs", `{"content":"a"}`, 201)
	b := get("POST", "/api/v3/repos/acme/svc/git/blobs", `{"content":"b"}`, 201)
	if a["sha"] == b["sha"] {
		t.Fatalf("blob shas equal: %v", a["sha"])
	}
	ref := get("POST", "/api/v3/repos/acme/svc/git/refs", `{"ref":"refs/heads/x","sha":"abc"}`, 201)
	if ref["ref"] != "refs/heads/x" {
		t.Fatalf("ref: %v", ref)
	}
	get("POST", "/api/v3/orgs/acme/repos", `{"name":"other"}`, 201)
	for _, r := range []string{"svc", "other"} { // PR numbers count per repo
		pr := get("POST", "/api/v3/repos/acme/"+r+"/pulls", `{"title":"t","head":"x","base":"main"}`, 201)
		if pr["number"] != 1.0 || pr["html_url"] != "http://example.com/acme/"+r+"/pull/1" {
			t.Fatalf("pr in %s: %v", r, pr)
		}
	}
	get("GET", "/api/v3/repos/acme/svc/pulls/1", "", 200)
	get("PUT", "/api/v3/repos/acme/svc/branches/main/protection", `{}`, 200)
	get("POST", "/api/graphql", `{"query":"{ x }"}`, 200)
	if u := get("GET", "/api/v3/users/acme", "", 200); u["login"] != "acme" {
		t.Fatalf("user: %v", u)
	}
}

// Review of MOCKAPOT-9: structured PR head/base, branches with "/",
// private/visibility agree, and the api.github.com paths (no /api/v3).
func TestPresetGithubShapes(t *testing.T) {
	dir := t.TempDir()
	_, err := preset.Apply("github", dir, false)
	must(t, err)
	stubs, err := stub.Open(dir)
	must(t, err)
	res, err := resource.Open(dir)
	must(t, err)
	jr, _ := journal.New(100, "")
	s := &Server{Stubs: stubs, Res: res, Journal: jr}
	s.Init(false, "")
	get := func(method, path, body string, want int) map[string]any {
		t.Helper()
		w := do(s, method, path, body)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}
	for _, api := range []string{"/api/v3", ""} {
		repo := get("POST", api+"/orgs/acme/repos", `{"name":"svc"}`, 201)
		if repo["private"] != true || repo["visibility"] != "private" {
			t.Errorf("%q private/visibility: %v %v", api, repo["private"], repo["visibility"])
		}
		// A second create answers like GitHub: 422 with errors[].
		dup := get("POST", api+"/orgs/acme/repos", `{"name":"svc"}`, 422)
		if errs, _ := dup["errors"].([]any); dup["message"] != "Repository creation failed." || len(errs) != 1 || errs[0].(map[string]any)["field"] != "name" {
			t.Errorf("%q duplicate repo body: %v", api, dup)
		}
		pr := get("POST", api+"/repos/acme/svc/pulls", `{"title":"t","head":"feature/new-service","base":"main"}`, 201)
		head, _ := pr["head"].(map[string]any)
		base, _ := pr["base"].(map[string]any)
		if head["ref"] != "feature/new-service" || base["ref"] != "main" || len(head["sha"].(string)) != 40 {
			t.Errorf("%q PR head/base: %v %v", api, pr["head"], pr["base"])
		}
		if pr["title"] != "t" || pr["number"] != float64(1) {
			t.Errorf("%q PR fields: %v", api, pr)
		}
		if got := get("GET", api+"/repos/acme/svc/pulls/1", "", 200)["head"].(map[string]any)["ref"]; got != "feature/new-service" {
			t.Errorf("%q stored head: %v", api, got)
		}
		// octokit sends head as "owner:branch": ref is the branch, label adds the owner once.
		pr2 := get("POST", api+"/repos/acme/svc/pulls", `{"title":"t2","head":"acme:add-codeowners","base":"acme:main"}`, 201)
		h2, _ := pr2["head"].(map[string]any)
		b2, _ := pr2["base"].(map[string]any)
		if h2["ref"] != "add-codeowners" || h2["label"] != "acme:add-codeowners" || b2["ref"] != "main" {
			t.Errorf("%q owner:branch head: %v %v", api, pr2["head"], pr2["base"])
		}
		ref := get("PATCH", api+"/repos/acme/svc/git/refs/heads/feature/new-service", `{"sha":"abc"}`, 200)
		if ref["ref"] != "refs/heads/feature/new-service" {
			t.Errorf("%q ref with slash: %v", api, ref["ref"])
		}
		if u := get("GET", api+"/users/octo", "", 200); u["login"] != "octo" {
			t.Errorf("%q user login: %v", api, u["login"])
		}
	}
	// A PR without head is refused, as GitHub does.
	get("POST", "/repos/acme/svc/pulls", `{"title":"x","base":"main"}`, 422)
	// graphql on both paths
	get("POST", "/api/graphql", `{"query":"query { viewer { login } }"}`, 200)
	get("POST", "/graphql", `{"query":"query { viewer { login } }"}`, 200)
}

// {{host}} follows the Host header unless -public-host fixes it.
func TestResourceHostAndPublicHost(t *testing.T) {
	dir := t.TempDir()
	_, err := preset.Apply("github", dir, false)
	must(t, err)
	stubs, err := stub.Open(dir)
	must(t, err)
	res, err := resource.Open(dir)
	must(t, err)
	s := &Server{Stubs: stubs, Res: res}
	s.Init(false, "")
	create := func(name, host string) string {
		req := httptest.NewRequest("POST", "/api/v3/orgs/acme/repos", strings.NewReader(`{"name":"`+name+`"}`))
		req.Host = host
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		var m map[string]any
		json.Unmarshal(rr.Body.Bytes(), &m)
		u, _ := m["clone_url"].(string)
		return u
	}
	if a, b := create("a", "localhost:8180"), create("b", "127.0.0.1:8180"); !strings.Contains(a, "localhost:8180") || !strings.Contains(b, "127.0.0.1:8180") {
		t.Fatalf("Host header: %q %q", a, b)
	}
	res.PublicHost = "mock.local:8180"
	if c := create("c", "127.0.0.1:8180"); !strings.Contains(c, "mock.local:8180") {
		t.Fatalf("public host: %q", c)
	}
}
