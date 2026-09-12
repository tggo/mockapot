package server

import (
	"encoding/base64"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/gitrepo"
)

// The octokit createPullRequest path against -git-store: blob, tree, commit,
// ref through the REST API land in the bare repo, and contents reads them.
func TestGitRESTWritesTheRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	root := t.TempDir()
	s := stubServer(t)
	s.Git = &gitrepo.Handler{Root: root}
	call := func(method, path, body string, want int) any {
		t.Helper()
		rr := do(s, method, path, body)
		if rr.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, rr.Code, rr.Body.String())
		}
		var v any
		json.Unmarshal(rr.Body.Bytes(), &v)
		return v
	}
	obj := func(v any) map[string]any { return v.(map[string]any) }
	api := "/api/v3/repos/acme/svc"

	// Before anything exists: reads are 404.
	call("GET", api+"/contents/README.md", "", 404)

	// Initial commit on main.
	readme := obj(call("POST", api+"/git/blobs", `{"content":"# svc\n","encoding":"utf-8"}`, 201))["sha"].(string)
	tree := obj(call("POST", api+"/git/trees", `{"tree":[{"path":"README.md","mode":"100644","type":"blob","sha":"`+readme+`"}]}`, 201))["sha"].(string)
	c1 := obj(call("POST", api+"/git/commits", `{"message":"init","tree":"`+tree+`","parents":[]}`, 201))["sha"].(string)
	call("POST", api+"/git/refs", `{"ref":"refs/heads/main","sha":"`+c1+`"}`, 201)
	call("POST", api+"/git/refs", `{"ref":"refs/heads/main","sha":"`+c1+`"}`, 422) // exists

	// The PR path: base from the commits list, a nested file, a new branch.
	list := call("GET", api+"/commits?sha=main&per_page=1", "", 200).([]any)
	baseTree := obj(obj(obj(list[0])["commit"])["tree"])["sha"].(string)
	co := base64.StdEncoding.EncodeToString([]byte("* @acme/team\n"))
	blob := obj(call("POST", api+"/git/blobs", `{"content":"`+co+`","encoding":"base64"}`, 201))["sha"].(string)
	t2 := obj(call("POST", api+"/git/trees", `{"base_tree":"`+baseTree+`","tree":[{"path":".github/CODEOWNERS","mode":"100644","type":"blob","sha":"`+blob+`"}]}`, 201))["sha"].(string)
	c2 := obj(call("POST", api+"/git/commits", `{"message":"Add CODEOWNERS","tree":"`+t2+`","parents":["`+c1+`"],"author":{"name":"Bot","email":"bot@acme.dev"}}`, 201))
	if c2["message"] != "Add CODEOWNERS" || obj(c2["author"])["name"] != "Bot" {
		t.Fatalf("commit body: %v", c2)
	}
	call("POST", api+"/git/refs", `{"ref":"refs/heads/add-codeowners","sha":"`+c2["sha"].(string)+`"}`, 201)

	out, err := exec.Command("git", "--git-dir", filepath.Join(root, "acme", "svc.git"), "branch", "-a").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "add-codeowners") || !strings.Contains(string(out), "main") {
		t.Fatalf("branches in the bare repo: %s %v", out, err)
	}
	f := obj(call("GET", api+"/contents/.github/CODEOWNERS?ref=add-codeowners", "", 200))
	if got, _ := base64.StdEncoding.DecodeString(f["content"].(string)); string(got) != "* @acme/team\n" || f["sha"] != blob || f["encoding"] != "base64" {
		t.Fatalf("contents: %v", f)
	}
	call("GET", api+"/contents/.github/CODEOWNERS?ref=main", "", 404)
	if dir := call("GET", api+"/contents/?ref=add-codeowners", "", 200).([]any); len(dir) != 2 {
		t.Fatalf("root listing: %v", dir)
	}
	if r := obj(call("GET", api+"/git/ref/heads/add-codeowners", "", 200)); obj(r["object"])["sha"] != c2["sha"] {
		t.Fatalf("get ref: %v", r)
	}

	// Moving main back is not a fast forward unless forced.
	call("PATCH", api+"/git/refs/heads/add-codeowners", `{"sha":"`+c1+`"}`, 422)
	call("PATCH", api+"/git/refs/heads/add-codeowners", `{"sha":"`+c1+`","force":true}`, 200)

	// The same calls on api.github.com paths, and an unknown tree sha.
	call("POST", "/repos/acme/svc/git/commits", `{"message":"x","tree":"`+strings.Repeat("0", 40)+`"}`, 422)
	if e := s.Journal.List("", 1)[0]; e.Source != "git" {
		t.Fatalf("journal source: %+v", e)
	}
}

// Without -git-store the preset's static stubs keep answering.
func TestGitRESTOffWithoutStore(t *testing.T) {
	s := stubServer(t)
	s.Git = &gitrepo.Handler{}
	if rr := do(s, "POST", "/repos/acme/svc/git/blobs", `{"content":"x"}`); rr.Code == 201 {
		t.Fatalf("sink mode must not answer git REST: %s", rr.Body.String())
	}
}
