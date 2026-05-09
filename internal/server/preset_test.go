package server

import (
	"encoding/json"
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
