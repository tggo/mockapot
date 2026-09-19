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

// Review fixes: delete through the API, client values never become git
// options, client mistakes are 422 not 500, odd repo names are refused.
func TestGitRESTEdges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	root := t.TempDir()
	s := stubServer(t)
	s.Git = &gitrepo.Handler{Root: root}
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		rr := do(s, method, path, body)
		if rr.Code != want {
			t.Fatalf("%s %s %s: %d %s", method, path, body, rr.Code, rr.Body.String())
		}
		var v map[string]any
		json.Unmarshal(rr.Body.Bytes(), &v)
		return v
	}
	api := "/api/v3/repos/acme/svc"
	a := call("POST", api+"/git/blobs", `{"content":"a"}`, 201)["sha"].(string)
	t1 := call("POST", api+"/git/trees", `{"tree":[{"path":"a.txt","mode":"100644","type":"blob","sha":"`+a+`"},{"path":"dir/b.txt","mode":"100644","type":"blob","content":"b"}]}`, 201)["sha"].(string)

	// sha null deletes a path (it was a 500 in a bare repo).
	t2 := call("POST", api+"/git/trees", `{"base_tree":"`+t1+`","tree":[{"path":"a.txt","mode":"100644","type":"blob","sha":null}]}`, 201)
	if list := t2["tree"].([]any); len(list) != 1 || list[0].(map[string]any)["path"] != "dir" {
		t.Fatalf("after delete: %v", t2["tree"])
	}

	// A path that looks like an option is just a file name.
	call("POST", api+"/git/trees", `{"tree":[{"path":"--stdin","mode":"100644","type":"blob","content":"x"}]}`, 201)

	// Client mistakes are 422.
	for _, b := range []string{
		`{"tree":[{"path":"x","mode":"1,2,3","sha":"` + a + `"}]}`,
		`{"tree":[{"path":"x","mode":"100644","sha":"--help"}]}`,
		`{"tree":[{"path":"x","mode":"100644","sha":"` + t1 + `"}]}`, // a tree as a blob
		`{"base_tree":"-x","tree":[]}`,
	} {
		call("POST", api+"/git/trees", b, 422)
	}
	c := call("POST", api+"/git/commits", `{"message":"m","tree":"`+t1+`"}`, 201)["sha"].(string)
	call("POST", api+"/git/commits", `{"message":"m","tree":"`+t1+`","author":{"name":"a","email":"e","date":"garbage"}}`, 422)
	call("POST", api+"/git/commits", `{"message":"m","tree":"--help"}`, 422)
	for _, ref := range []string{"refs/heads/a b", "refs/heads/../../config", "refs/heads/-x", "refs/heads/.hidden", "HEAD"} {
		call("POST", api+"/git/refs", `{"ref":"`+ref+`","sha":"`+c+`"}`, 422)
	}
	call("POST", api+"/git/refs", `{"ref":"refs/heads/main","sha":"`+c+`"}`, 201)

	// Option-looking refs on reads are 404, never run as options.
	for _, q := range []string{"--help", "--output=/tmp/x", "-x^{commit}"} {
		call("GET", api+"/contents/a.txt?ref="+q, "", 404)
		call("GET", api+"/commits?sha="+q, "", 404)
	}

	// "." as owner or ".git" as name does not create odd dirs.
	call("POST", "/api/v3/repos/./svc/git/blobs", `{"content":"x"}`, 404)
	call("POST", "/api/v3/repos/acme/.git/git/blobs", `{"content":"x"}`, 404)
	if got, _ := filepath.Glob(filepath.Join(root, "*.git")); len(got) != 0 {
		t.Fatalf("repo outside an owner dir: %v", got)
	}
}

// octokit's createPullRequest probes a file with HEAD before deleting it.
func TestGitRESTHead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	s := stubServer(t)
	s.Git = &gitrepo.Handler{Root: t.TempDir()}
	api := "/repos/acme/svc"
	tr := do(s, "POST", api+"/git/trees", `{"tree":[{"path":"a.txt","content":"a"}]}`)
	var tm map[string]any
	json.Unmarshal(tr.Body.Bytes(), &tm)
	cm := do(s, "POST", api+"/git/commits", `{"message":"m","tree":"`+tm["sha"].(string)+`"}`)
	var c map[string]any
	json.Unmarshal(cm.Body.Bytes(), &c)
	do(s, "POST", api+"/git/refs", `{"ref":"refs/heads/main","sha":"`+c["sha"].(string)+`"}`)
	if rr := do(s, "HEAD", api+"/contents/a.txt?ref=main", ""); rr.Code != 200 {
		t.Fatalf("HEAD existing: %d", rr.Code)
	}
	if rr := do(s, "HEAD", api+"/contents/nope.txt?ref=main", ""); rr.Code != 404 {
		t.Fatalf("HEAD missing: %d", rr.Code)
	}
}

// Second review: remaining client mistakes are 422/404, never 500.
func TestGitRESTEdges2(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	root := t.TempDir()
	s := stubServer(t)
	s.Git = &gitrepo.Handler{Root: root}
	post := func(path, body string) (int, map[string]any) {
		rr := do(s, "POST", path, body)
		var v map[string]any
		json.Unmarshal(rr.Body.Bytes(), &v)
		return rr.Code, v
	}
	api := "/repos/acme/svc"
	_, tr := post(api+"/git/trees", `{"tree":[{"path":"a","content":"a"}]}`)
	_, c := post(api+"/git/commits", `{"message":"m","tree":"`+tr["sha"].(string)+`"}`)
	sha := c["sha"].(string)
	if code, _ := post(api+"/git/refs", `{"ref":"refs/heads/main","sha":"`+sha+`"}`); code != 201 {
		t.Fatal(code)
	}
	cases := []struct {
		path, body string
		want       int
	}{
		{api + "/git/refs", `{"ref":"refs/heads//x","sha":"` + sha + `"}`, 422},
		{api + "/git/refs", `{"ref":"refs/heads/main/sub","sha":"` + sha + `"}`, 422},
		{api + "/git/refs", `{"ref":"refs/heads/y","sha":"main"}`, 422},
		{api + "/git/commits", `{"message":"m","tree":"` + tr["sha"].(string) + `","author":{"name":"a","email":"e","date":"1800-01-01T00:00:00Z"}}`, 422},
		{api + "/git/trees", `{"tree":[{"path":"../x","content":"x"}]}`, 422},
		{api + "/git/trees", `{"tree":[{"path":".git/config","content":"x"}]}`, 422},
		{api + "/git/trees", `{"tree":[{"path":"a//b","content":"x"}]}`, 422},
		{api + "/git/trees", `{"tree":[{"path":"a/","content":"x"}]}`, 422},
		{"/repos/" + strings.Repeat("o", 300) + "/svc/git/blobs", `{"content":"x"}`, 404},
		{"/repos/-x/svc/git/blobs", `{"content":"x"}`, 404},
		{"/repos/a%20b/svc/git/blobs", `{"content":"x"}`, 404},
		{"/repos/%C3%A9/svc/git/blobs", `{"content":"x"}`, 404},
	}
	for _, tc := range cases {
		if code, b := post(tc.path, tc.body); code != tc.want {
			t.Errorf("%s %s: %d %v", tc.path, tc.body, code, b)
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(root, "*"))
	if len(dirs) != 1 || filepath.Base(dirs[0]) != "acme" {
		t.Fatalf("dirs in git root: %v", dirs)
	}
}
