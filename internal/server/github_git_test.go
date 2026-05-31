package server

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/gitrepo"
)

// gitRun runs git in dir and fails the test on error.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// seedRepo makes <root>/<owner>/<name>.git with main (README, workflow) and
// feature (main + one changed and one added file).
func seedRepo(t *testing.T, root, owner, name string) (main, feature string) {
	t.Helper()
	bare := filepath.Join(root, owner, name+".git")
	must(t, os.MkdirAll(filepath.Dir(bare), 0o755))
	gitRun(t, root, "init", "--bare", "-q", "-b", "main", bare)
	wt := t.TempDir()
	gitRun(t, wt, "init", "-q", "-b", "main")
	must(t, os.MkdirAll(filepath.Join(wt, ".github", "workflows"), 0o755))
	must(t, os.WriteFile(filepath.Join(wt, "README.md"), []byte("hi\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(wt, ".github", "workflows", "bootstrap.yml"), []byte("on: workflow_dispatch\n"), 0o644))
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "commit", "-q", "-m", "init")
	main = gitRun(t, wt, "rev-parse", "HEAD")
	gitRun(t, wt, "checkout", "-q", "-b", "feature/x")
	must(t, os.WriteFile(filepath.Join(wt, "README.md"), []byte("hi\nthere\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(wt, "main.tf"), []byte("a\nb\n"), 0o644))
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "commit", "-q", "-m", "change")
	feature = gitRun(t, wt, "rev-parse", "HEAD")
	gitRun(t, wt, "push", "-q", bare, "main", "feature/x")
	return main, feature
}

func githubGitServer(t *testing.T) (*Server, string) {
	s := githubServer(t)
	root := t.TempDir()
	s.Git = &gitrepo.Handler{Root: root}
	return s, root
}

// MOCKAPOT-39 and the sha part of 40: PR refs are checked and their shas are
// the branch tips; default_branch must exist.
func TestGitHubPullRefsFromGit(t *testing.T) {
	s, root := githubGitServer(t)
	mainSHA, featSHA := seedRepo(t, root, "acme", "infra")
	R := "/api/v3/repos/acme/infra"
	ghCall(t, s, "POST", "/api/v3/orgs/acme/repos", `{"name":"infra"}`, 201)
	for _, body := range []string{`{"head":"nope","base":"main"}`, `{"head":"feature/x","base":"nope"}`} {
		e := obj(ghCall(t, s, "POST", R+"/pulls", body, 422))
		if e["message"] != "Validation Failed" {
			t.Fatalf("%s: %v", body, e)
		}
	}
	pr := obj(ghCall(t, s, "POST", R+"/pulls", `{"head":"acme:feature/x","base":"main"}`, 201))
	if obj(pr["head"])["sha"] != featSHA || obj(pr["base"])["sha"] != mainSHA {
		t.Fatalf("shas: %v %v", pr["head"], pr["base"])
	}
	if got := obj(ghCall(t, s, "GET", R+"/pulls/1", "", 200)); obj(got["head"])["sha"] != featSHA {
		t.Fatalf("stored sha: %v", got["head"])
	}
	ghCall(t, s, "PATCH", R, `{"default_branch":"develop"}`, 422)
	ghCall(t, s, "PATCH", R, `{"default_branch":"feature/x"}`, 200)
	// a repo with nothing pushed: no git checks
	ghCall(t, s, "POST", "/api/v3/repos/acme/empty/pulls", `{"head":"a","base":"b"}`, 201)
}

// MOCKAPOT-40: comments and labels, numbers shared with issues, global ids,
// PR files from git.
func TestGitHubCommentsLabelsFiles(t *testing.T) {
	s, root := githubGitServer(t)
	seedRepo(t, root, "acme", "infra")
	R := "/repos/acme/infra"
	ghCall(t, s, "POST", R+"/pulls", `{"head":"feature/x","base":"main"}`, 201)
	is := obj(ghCall(t, s, "POST", R+"/issues", `{"title":"lock"}`, 201))
	if is["number"] != float64(2) {
		t.Fatalf("issues and pulls share numbers: %v", is["number"])
	}
	c1 := obj(ghCall(t, s, "POST", R+"/issues/1/comments", `{"body":"atlantis plan"}`, 201))
	c2 := obj(ghCall(t, s, "POST", R+"/issues/2/comments", `{"body":"x"}`, 201))
	if c1["id"] == c2["id"] {
		t.Fatalf("comment ids must be unique: %v", c1["id"])
	}
	ghCall(t, s, "POST", "/repos/other/repo/issues/1/comments", `{"body":"x"}`, 404)
	ghCall(t, s, "POST", R+"/issues/9/comments", `{"body":"x"}`, 404)
	if l := list(ghCall(t, s, "GET", R+"/issues/1/comments", "", 200)); len(l) != 1 || obj(l[0])["body"] != "atlantis plan" {
		t.Fatalf("comments: %v", l)
	}
	ghCall(t, s, "PATCH", R+"/issues/comments/"+itoa(c1["id"]), `{"body":"edited"}`, 200)
	// labels
	if l := list(ghCall(t, s, "POST", R+"/issues/1/labels", `{"labels":["plan","infra"]}`, 200)); len(l) != 2 {
		t.Fatalf("labels: %v", l)
	}
	ghCall(t, s, "POST", R+"/issues/1/labels", `["plan","automerge"]`, 200)
	ghCall(t, s, "DELETE", R+"/issues/1/labels/infra", "", 200)
	ghCall(t, s, "DELETE", R+"/issues/1/labels/nope", "", 404)
	pr := obj(ghCall(t, s, "GET", R+"/pulls/1", "", 200))
	if ls := list(pr["labels"]); len(ls) != 2 || obj(ls[1])["name"] != "automerge" {
		t.Fatalf("labels on PR: %v", pr["labels"])
	}
	ghCall(t, s, "POST", R+"/issues/7/labels", `["x"]`, 404)
	// files
	files := list(ghCall(t, s, "GET", R+"/pulls/1/files", "", 200))
	got := map[string]string{}
	for _, f := range files {
		got[obj(f)["filename"].(string)] = obj(f)["status"].(string)
		if sha, _ := obj(f)["sha"].(string); len(sha) != 40 || obj(f)["changes"] == float64(0) {
			t.Fatalf("file sha/changes: %v", f)
		}
	}
	if len(got) != 2 || got["README.md"] != "modified" || got["main.tf"] != "added" {
		t.Fatalf("files: %v", files)
	}
	ghCall(t, s, "GET", R+"/pulls/5/files", "", 404)
}

// MOCKAPOT-38: branches, compare, rulesets.
func TestGitHubBranchesCompareRules(t *testing.T) {
	s, root := githubGitServer(t)
	mainSHA, featSHA := seedRepo(t, root, "acme", "infra")
	R := "/api/v3/repos/acme/infra"
	bs := list(ghCall(t, s, "GET", R+"/branches", "", 200))
	if len(bs) != 2 {
		t.Fatalf("branches: %v", bs)
	}
	b := obj(ghCall(t, s, "GET", R+"/branches/feature/x", "", 200))
	if b["name"] != "feature/x" || obj(b["commit"])["sha"] != featSHA {
		t.Fatalf("branch: %v", b)
	}
	ghCall(t, s, "GET", R+"/branches/nope", "", 404)
	c := obj(ghCall(t, s, "GET", R+"/compare/main...feature/x", "", 200))
	if c["status"] != "ahead" || c["ahead_by"] != float64(1) || c["behind_by"] != float64(0) || len(list(c["files"])) != 2 || obj(c["merge_base_commit"])["sha"] != mainSHA {
		t.Fatalf("compare: %v", c)
	}
	if c := obj(ghCall(t, s, "GET", R+"/compare/feature/x...main", "", 200)); c["status"] != "behind" {
		t.Fatalf("behind: %v", c["status"])
	}
	ghCall(t, s, "GET", R+"/compare/main...nope", "", 404)
	// rulesets: fixtures through the API
	ghCall(t, s, "POST", R+"/rulesets", `{"name":"protect main","rules":[{"type":"pull_request","parameters":{"required_approving_review_count":1}},{"type":"deletion"}]}`, 201)
	ghCall(t, s, "POST", R+"/rulesets", `{"name":"features","conditions":{"ref_name":{"include":["refs/heads/feature/**"],"exclude":[]}},"rules":[{"type":"required_signatures"}]}`, 201)
	ghCall(t, s, "POST", R+"/rulesets", `{"name":"off","enforcement":"disabled","conditions":{"ref_name":{"include":["~ALL"],"exclude":[]}},"rules":[{"type":"creation"}]}`, 201)
	if r := list(ghCall(t, s, "GET", R+"/rules/branches/main", "", 200)); len(r) != 2 || obj(r[0])["type"] != "pull_request" || obj(r[0])["ruleset_source"] != "acme/infra" {
		t.Fatalf("main rules: %v", r)
	}
	if r := list(ghCall(t, s, "GET", R+"/rules/branches/feature/x", "", 200)); len(r) != 1 || obj(r[0])["type"] != "required_signatures" {
		t.Fatalf("feature rules: %v", r)
	}
	if n := len(list(ghCall(t, s, "GET", R+"/rulesets", "", 200))); n != 3 {
		t.Fatalf("rulesets: %d", n)
	}
}

// MOCKAPOT-36: generate copies the template's repo; dispatch needs the
// workflow file.
func TestGitHubGenerateFromTemplate(t *testing.T) {
	s, root := githubGitServer(t)
	mainSHA, _ := seedRepo(t, root, "acme", "skeleton")
	g := obj(ghCall(t, s, "POST", "/api/v3/repos/acme/skeleton/generate", `{"owner":"acme","name":"svc","private":true}`, 201))
	if g["full_name"] != "acme/svc" || obj(g["template_repository"])["full_name"] != "acme/skeleton" {
		t.Fatalf("generate: %v", g)
	}
	ghCall(t, s, "POST", "/api/v3/repos/acme/skeleton/generate", `{"owner":"acme","name":"svc"}`, 422)
	ghCall(t, s, "GET", "/api/v3/repos/acme/svc", "", 200)
	bs := list(ghCall(t, s, "GET", "/api/v3/repos/acme/svc/branches", "", 200))
	if len(bs) != 1 || obj(bs[0])["name"] != "main" || obj(obj(bs[0])["commit"])["sha"] != mainSHA {
		t.Fatalf("generated branches (default only): %v", bs)
	}
	ghCall(t, s, "POST", "/api/v3/repos/acme/skeleton/generate", `{"owner":"acme","name":"svc2","include_all_branches":true}`, 201)
	if n := len(list(ghCall(t, s, "GET", "/api/v3/repos/acme/svc2/branches", "", 200))); n != 2 {
		t.Fatalf("all branches: %d", n)
	}
	if n := len(list(ghCall(t, s, "GET", "/api/v3/orgs/acme/repos", "", 200))); n != 2 {
		t.Fatalf("org lists generated repos: %d", n)
	}
	ghCall(t, s, "POST", "/api/v3/repos/acme/svc/actions/workflows/bootstrap.yml/dispatches", `{"ref":"main"}`, 204)
	ghCall(t, s, "POST", "/api/v3/repos/acme/svc/actions/workflows/missing.yml/dispatches", `{"ref":"main"}`, 404)
	// a template that was never pushed: the record only
	ghCall(t, s, "POST", "/api/v3/repos/acme/ghost/generate", `{"owner":"acme","name":"svc3"}`, 201)
}

// itoa prints a JSON number id as an integer.
func itoa(v any) string { return fmt.Sprintf("%.0f", v.(float64)) }
