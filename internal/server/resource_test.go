package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tggo/mockapot/internal/resource"
)

const reposRule = `{"name":"github-repos","collection":"/api/v3/orgs/{owner}/repos","item":"/api/v3/repos/{owner}/{name}",
  "fromBody":{"name":"$.name"},"conflictStatus":422,
  "defaults":{"id":"{{seq}}","full_name":"{{owner}}/{{name}}","clone_url":"http://h/{{owner}}/{{name}}.git","permissions":{"admin":true},"private":false}}`

func withResources(t *testing.T) *Server {
	t.Helper()
	s := setup(t)
	res, err := resource.Open(s.Stubs.Dir())
	must(t, err)
	s.Res = res
	if w := do(s, "POST", "/__admin/resources", reposRule); w.Code != 201 {
		t.Fatalf("add rule: %d %s", w.Code, w.Body.String())
	}
	return s
}

func jsonOf(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %s", b)
	}
	return m
}

func TestResourceLifecycle(t *testing.T) {
	s := withResources(t)

	if w := do(s, "GET", "/api/v3/repos/betterme-dev/new-svc", ""); w.Code != 404 {
		t.Fatalf("before create: %d", w.Code)
	}
	w := do(s, "POST", "/api/v3/orgs/betterme-dev/repos", `{"name":"new-svc","private":true}`)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	got := jsonOf(t, w.Body.Bytes())
	if got["full_name"] != "betterme-dev/new-svc" || got["private"] != true || got["id"] != 1.0 ||
		got["permissions"].(map[string]any)["admin"] != true {
		t.Fatalf("created: %v", got)
	}
	if w := do(s, "POST", "/api/v3/orgs/betterme-dev/repos", `{"name":"new-svc"}`); w.Code != 422 {
		t.Fatalf("second create must conflict: %d", w.Code)
	}
	if w := do(s, "GET", "/api/v3/repos/betterme-dev/new-svc", ""); w.Code != 200 || jsonOf(t, w.Body.Bytes())["clone_url"] != "http://h/betterme-dev/new-svc.git" {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	do(s, "POST", "/api/v3/orgs/betterme-dev/repos", `{"name":"second"}`)
	do(s, "POST", "/api/v3/orgs/other/repos", `{"name":"elsewhere"}`)
	var list []map[string]any
	must(t, json.Unmarshal(do(s, "GET", "/api/v3/orgs/betterme-dev/repos", "").Body.Bytes(), &list))
	if len(list) != 2 || list[0]["name"] != "new-svc" || list[1]["id"] != 2.0 {
		t.Fatalf("list: %v", list)
	}
	if w := do(s, "PATCH", "/api/v3/repos/betterme-dev/new-svc", `{"description":"x"}`); w.Code != 200 || jsonOf(t, w.Body.Bytes())["description"] != "x" {
		t.Fatalf("patch: %d %s", w.Code, w.Body.String())
	}
	if w := do(s, "POST", "/api/v3/orgs/betterme-dev/repos", `{"private":true}`); w.Code != 422 {
		t.Fatalf("create without name: %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/v3/repos/betterme-dev/new-svc", ""); w.Code != 204 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := do(s, "GET", "/api/v3/repos/betterme-dev/new-svc", ""); w.Code != 404 {
		t.Fatalf("after delete: %d", w.Code)
	}

	e := s.Journal.List("state", 1)[0]
	if e.Mapping != "github-repos" || e.Detail == "" {
		t.Fatalf("journal: %+v", e)
	}
	var snap resource.Snapshot
	must(t, json.Unmarshal(do(s, "GET", "/__admin/resources", "").Body.Bytes(), &snap))
	if len(snap.Items["github-repos"]) != 2 {
		t.Fatalf("snapshot: %+v", snap.Items)
	}
	do(s, "DELETE", "/__admin/resources", "")
	if w := do(s, "GET", "/api/v3/repos/betterme-dev/second", ""); w.Code != 404 {
		t.Fatalf("after reset: %d", w.Code)
	}
}

// A stub for one exact item still wins over the resource rule.
func TestResourceStubWins(t *testing.T) {
	s := withResources(t)
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/api/v3/repos/o/pinned"},"response":{"body":"stub"}}`)
	if got := do(s, "GET", "/api/v3/repos/o/pinned", "").Body.String(); got != "stub" {
		t.Fatalf("stub must win: %q", got)
	}
}

func TestResourceRulesValidated(t *testing.T) {
	s := withResources(t)
	for _, bad := range []string{
		`{"name":"x","collection":"/a/{o}","item":"/b/{o}/{name}"}`, // {name} from nowhere
		`{"name":"x","collection":"a","item":"/b"}`,
		`{"name":"x","collection":"/a","item":"/b/{id}","fromBody":{"id":"id"}}`,
		`{"name":"x","collection":"/a","item":"/b","defaults":[1]}`,
	} {
		if w := do(s, "POST", "/__admin/resources", bad); w.Code != 400 {
			t.Errorf("accepted %s: %d", bad, w.Code)
		}
	}
}

func TestResourcePersist(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "resources.json"), []byte(`{"persist":true,"resources":[`+reposRule+`]}`), 0o644))
	a, err := resource.Open(dir)
	must(t, err)
	s := setup(t)
	s.Res = a
	do(s, "POST", "/api/v3/orgs/o/repos", `{"name":"kept"}`)

	b, err := resource.Open(dir) // a restart
	must(t, err)
	s.Res = b
	if w := do(s, "GET", "/api/v3/repos/o/kept", ""); w.Code != 200 {
		t.Fatalf("not persisted: %d", w.Code)
	}
	if w := do(s, "POST", "/api/v3/orgs/o/repos", `{"name":"next"}`); jsonOf(t, w.Body.Bytes())["id"] != 2.0 {
		t.Fatalf("seq not persisted: %s", w.Body.String())
	}
}

// Reviewer's blocker: GET serialised the live item map outside the lock while
// a PATCH wrote to it. Run with -race.
func TestResourceConcurrentGetPatch(t *testing.T) {
	s := withResources(t)
	do(s, "POST", "/api/v3/orgs/o/repos", `{"name":"r"}`)
	done := make(chan bool)
	for g := 0; g < 4; g++ {
		go func(g int) {
			for i := 0; i < 200; i++ {
				if g%2 == 0 {
					do(s, "GET", "/api/v3/repos/o/r", "")
				} else {
					do(s, "PATCH", "/api/v3/repos/o/r", fmt.Sprintf(`{"k%d":%d}`, i%7, i))
				}
				do(s, "GET", "/__admin/resources", "")
			}
			done <- true
		}(g)
	}
	for g := 0; g < 4; g++ {
		<-done
	}
}

// Reviewer: DELETE left the key in the creation order, so a re-create listed twice.
func TestResourceDeleteRecreateListsOnce(t *testing.T) {
	s := withResources(t)
	do(s, "POST", "/api/v3/orgs/o/repos", `{"name":"r"}`)
	do(s, "DELETE", "/api/v3/repos/o/r", "")
	do(s, "POST", "/api/v3/orgs/o/repos", `{"name":"r"}`)
	var list []map[string]any
	must(t, json.Unmarshal(do(s, "GET", "/api/v3/orgs/o/repos", "").Body.Bytes(), &list))
	if len(list) != 1 {
		t.Fatalf("listed %d times", len(list))
	}
}

// Reviewer: a collection var that the item path does not repeat
// (/orgs/{org}/projects -> /projects/{seq}) made the list always empty.
func TestResourceListWhenItemDropsCollectionVars(t *testing.T) {
	s := withResources(t)
	if w := do(s, "POST", "/__admin/resources", `{"name":"projects","collection":"/orgs/{org}/projects","item":"/projects/{seq}"}`); w.Code != 201 {
		t.Fatalf("rule: %s", w.Body.String())
	}
	do(s, "POST", "/orgs/a/projects", `{"title":"one"}`)
	do(s, "POST", "/orgs/b/projects", `{"title":"two"}`)
	var list []map[string]any
	must(t, json.Unmarshal(do(s, "GET", "/orgs/a/projects", "").Body.Bytes(), &list))
	if len(list) != 1 || list[0]["title"] != "one" {
		t.Fatalf("list: %v", list)
	}
}
