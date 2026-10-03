package server

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tggo/mockapot/internal/resource"
)

// Regressions from the independent review of MOCKAPOT 36-43.
func TestGitHubReviewFixes(t *testing.T) {
	s, root := githubGitServer(t)
	_, featSHA := seedRepo(t, root, "acme", "infra")
	R := "/api/v3/repos/acme/infra"
	ghCall(t, s, "POST", "/api/v3/orgs/acme/repos", `{"name":"infra"}`, 201)

	// 1. PATCH default_branch moves HEAD and the ~DEFAULT_BRANCH rules with it
	ghCall(t, s, "POST", R+"/rulesets", `{"name":"default","rules":[{"type":"deletion"}]}`, 201)
	ghCall(t, s, "PATCH", R, `{"default_branch":"feature/x"}`, 200)
	if n := len(list(ghCall(t, s, "GET", R+"/rules/branches/main", "", 200))); n != 0 {
		t.Fatalf("main is no longer default: %d rules", n)
	}
	if n := len(list(ghCall(t, s, "GET", R+"/rules/branches/feature/x", "", 200))); n != 1 {
		t.Fatalf("feature/x is default: %d rules", n)
	}
	if g := s.Git.Repo("acme", "infra"); g.Default() != "feature/x" {
		t.Fatalf("HEAD: %s", g.Default())
	}
	ghCall(t, s, "PATCH", R, `{"default_branch":null}`, 422)

	// 2. non-ASCII file names come back as they are
	wt := t.TempDir()
	gitRun(t, wt, "clone", "-q", filepath.Join(root, "acme", "infra.git"), ".")
	gitRun(t, wt, "checkout", "-q", "-b", "uni")
	must(t, os.MkdirAll(filepath.Join(wt, "é дир"), 0o755))
	must(t, os.WriteFile(filepath.Join(wt, "é дир", "файл.txt"), []byte("x\n"), 0o644))
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "u")
	gitRun(t, wt, "push", "-q", "origin", "uni")
	c := obj(ghCall(t, s, "GET", R+"/compare/feature/x...uni", "", 200))
	f := obj(list(c["files"])[0])
	if f["filename"] != "é дир/файл.txt" || len(f["sha"].(string)) != 40 || f["additions"] != float64(1) {
		t.Fatalf("non-ASCII file: %v", f)
	}

	// 3. a null state in PATCH does not hide the PR from every list
	ghCall(t, s, "POST", R+"/pulls", `{"head":"uni","base":"main"}`, 201)
	ghCall(t, s, "PATCH", R+"/pulls/1", `{"state":null,"title":null}`, 200)
	if n := len(list(ghCall(t, s, "GET", R+"/pulls", "", 200))); n != 1 {
		t.Fatalf("PR hidden after null state: %d", n)
	}

	// 5. a dispatched run carries the ref's real tip
	ghCall(t, s, "POST", R+"/actions/workflows/bootstrap.yml/dispatches", `{"ref":"feature/x"}`, 204)
	run := obj(list(obj(ghCall(t, s, "GET", R+"/actions/runs", "", 200))["workflow_runs"])[0])
	if run["head_sha"] != featSHA {
		t.Fatalf("run head_sha %v, want %s", run["head_sha"], featSHA)
	}

	// 6. generate refuses names that are not names
	for _, b := range []string{`{"owner":"..","name":"x"}`, `{"owner":"acme","name":"../../esc"}`, `{"owner":"acme"}`} {
		ghCall(t, s, "POST", R+"/generate", b, 422)
	}

	// 7. concurrent label adds are not lost; odd bodies
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			do(s, "POST", R+"/issues/1/labels", fmt.Sprintf(`{"labels":["l%d"]}`, i))
		}(i)
	}
	wg.Wait()
	if n := len(list(ghCall(t, s, "GET", R+"/issues/1/labels", "", 200))); n != 20 {
		t.Fatalf("labels after 20 concurrent adds: %d", n)
	}
	ghCall(t, s, "PUT", R+"/issues/1/labels", `{"labels":[{"name":null},"ok","ok",""]}`, 200)
	if l := list(ghCall(t, s, "GET", R+"/issues/1/labels", "", 200)); len(l) != 1 || obj(l[0])["name"] != "ok" {
		t.Fatalf("odd label body: %v", l)
	}
	if l := list(ghCall(t, s, "POST", R+"/issues/1/labels", `{"labels":"solo"}`, 200)); len(l) != 2 {
		t.Fatalf("single string label: %v", l)
	}

	// 8. a bad per_page is the default 30, as on GitHub
	for i := 0; i < 2; i++ {
		ghCall(t, s, "POST", R+"/issues", `{"title":"t"}`, 201)
	}
	for _, q := range []string{"per_page=-5", "per_page=abc", "per_page=0&page=0"} {
		if n := len(list(ghCall(t, s, "GET", R+"/issues?"+q, "", 200))); n != 2 {
			t.Fatalf("%s: %d", q, n)
		}
	}
}

// 4. a state file from before {{gid}}: new ids start above every create so far.
func TestGIDFromOldState(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "resources.json"), []byte(`{"persist":true,"resources":[
	  {"name":"c","collection":"/c","item":"/c/{gid}","defaults":{"id":"{{gid}}"}}]}`), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "resources.state.json"), []byte(`{"seqs":{"/c":3},
	  "items":{"c":{"/c/1":{"id":1},"/c/2":{"id":2},"/c/3":{"id":3}}},
	  "order":{"c":[{"key":"/c/1","coll":"/c"},{"key":"/c/2","coll":"/c"},{"key":"/c/3","coll":"/c"}]}}`), 0o644))
	res, err := resource.Open(dir)
	must(t, err)
	s := setup(t)
	s.Res = res
	if o := obj(ghCall(t, s, "POST", "/c", `{}`, 201)); o["id"] != float64(4) {
		t.Fatalf("id after old state: %v", o["id"])
	}
}
