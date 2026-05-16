package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/gitrepo"
)

func pktl(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func TestGitSinkPush(t *testing.T) {
	s := setup(t)
	s.Git = &gitrepo.Handler{}

	adv := do(s, "GET", "/o/r.git/info/refs?service=git-receive-pack", "")
	if adv.Code != 200 || !strings.HasPrefix(adv.Body.String(), "001f# service=git-receive-pack\n0000") ||
		!strings.Contains(adv.Body.String(), "side-band-64k") {
		t.Fatalf("advert: %d %q", adv.Code, adv.Body.String())
	}

	old, nw := strings.Repeat("0", 40), strings.Repeat("a", 40)
	body := pktl(old+" "+nw+" refs/heads/main\x00report-status side-band-64k\n") + "0000" + "PACK\x00\x00\x00\x02\xff"
	w := do(s, "POST", "/o/r.git/git-receive-pack", body)
	report := pktl("unpack ok\n") + pktl("ok refs/heads/main\n") + "0000"
	want := pktl("\x01"+report) + "0000" // side-band channel 1, then flush
	if w.Code != 200 || w.Body.String() != want {
		t.Fatalf("report: %d %q want %q", w.Code, w.Body.String(), want)
	}
	e := s.Journal.List("git", 1)[0]
	if !strings.Contains(e.Detail, "refs/heads/main → aaaaaaa") || e.ReqBodyEnc != "base64" {
		t.Fatalf("journal: %+v", e)
	}

	// Without side-band the report comes bare.
	body = pktl(old+" "+nw+" refs/heads/dev\x00report-status\n") + "0000"
	if w := do(s, "POST", "/o/r.git/git-receive-pack", body); w.Body.String() != pktl("unpack ok\n")+pktl("ok refs/heads/dev\n")+"0000" {
		t.Fatalf("no side-band: %q", w.Body.String())
	}
	// Garbage is a 400, not a fake success.
	if w := do(s, "POST", "/o/r.git/git-receive-pack", "zzzz"); w.Code != 400 {
		t.Fatalf("garbage: %d", w.Code)
	}
}

func TestGitStubStillWins(t *testing.T) {
	s := setup(t)
	s.Git = &gitrepo.Handler{}
	do(s, "POST", "/__admin/mappings", `{"request":{"method":"GET","urlPath":"/o/r.git/info/refs"},"response":{"body":"custom"}}`)
	if w := do(s, "GET", "/o/r.git/info/refs?service=git-receive-pack", ""); w.Body.String() != "custom" {
		t.Fatalf("stub must win over the git handler: %q", w.Body.String())
	}
}

func TestGitPathsNeedHandler(t *testing.T) {
	s := setup(t) // Git nil
	if w := do(s, "GET", "/o/r.git/info/refs?service=git-receive-pack", ""); w.Code != 404 {
		t.Fatalf("no handler: %d", w.Code)
	}
}

func TestGitRepoRoute(t *testing.T) {
	for path, ok := range map[string]bool{
		"/o/r.git/info/refs?service=git-receive-pack": true,
		"/o/r.git/info/refs?service=git-upload-pack":  true,
		"/o/r.git/info/refs":                          false, // dumb http
		"/o/r.git/git-receive-pack":                   true,
		"/a/../b.git/git-receive-pack":                false,
		"/api/v3/repos/o/r":                           false,
	} {
		if _, _, got := gitrepo.Repo(httptestReq(path)); got != ok {
			t.Errorf("%s: %v", path, got)
		}
	}
}

// TestGitStoreRealPush runs a real `git push` and `git clone` against store mode.
func TestGitStoreRealPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	s := setup(t)
	root := t.TempDir()
	s.Git = &gitrepo.Handler{Root: root}
	srv := httptestServer(s)
	defer srv.Close()

	if r, _ := http.Get(srv.URL + "/o/none.git/info/refs?service=git-upload-pack"); r.StatusCode != 404 {
		t.Fatalf("clone of a never-pushed repo: %d", r.StatusCode)
	}
	src := t.TempDir()
	run := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	run(src, "init", "-q", "-b", "main")
	run(src, "commit", "-q", "--allow-empty", "-m", "pushed through mockapot")
	run(src, "push", "-q", srv.URL+"/o/r.git", "main")
	if log := run(root+"/o/r.git", "log", "--format=%s"); !strings.Contains(log, "pushed through mockapot") {
		t.Fatalf("bare repo log: %q", log)
	}
	dst := t.TempDir()
	run(dst, "clone", "-q", srv.URL+"/o/r.git", "c")
	if log := run(dst+"/c", "log", "--format=%s"); !strings.Contains(log, "pushed through mockapot") {
		t.Fatalf("clone log: %q", log)
	}
}

func httptestReq(target string) *http.Request   { return httptest.NewRequest("GET", target, nil) }
func httptestServer(s *Server) *httptest.Server { return httptest.NewServer(s) }

func TestGitStoreNoSuffixResetAndParallelInit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	s := setup(t)
	root := t.TempDir()
	s.Git = &gitrepo.Handler{Root: root}
	srv := httptest.NewServer(s)
	defer srv.Close()

	work := t.TempDir()
	run := func(dir string, args ...string) (string, error) {
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_TERMINAL_PROMPT=0")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	mk := func(name, msg string) string {
		d := filepath.Join(work, name)
		os.MkdirAll(d, 0o755)
		run(d, "init", "-q", "-b", "main")
		os.WriteFile(filepath.Join(d, "f"), []byte(msg), 0o644)
		run(d, "add", ".")
		run(d, "commit", "-qm", msg)
		return d
	}
	// Push without .git, clone with .git: the same bare repo.
	a := mk("a", "first")
	if out, err := run(a, "push", srv.URL+"/acme/svc", "main"); err != nil {
		t.Fatalf("push without .git: %v %s", err, out)
	}
	if out, err := run(work, "clone", "-q", srv.URL+"/acme/svc.git", "c1"); err != nil {
		t.Fatalf("clone with .git: %v %s", err, out)
	}
	if got := do(s, "GET", "/__admin/git", "").Body.String(); !strings.Contains(got, `"acme/svc.git"`) || !strings.Contains(got, `"store"`) {
		t.Fatalf("list: %s", got)
	}
	// An unrelated history is rejected until the repos are reset.
	b := mk("b", "other")
	if _, err := run(b, "push", srv.URL+"/acme/svc", "main"); err == nil {
		t.Fatal("non-fast-forward push accepted before reset")
	}
	if got := do(s, "DELETE", "/__admin/resources?git=true", "").Body.String(); !strings.Contains(strings.Join(strings.Fields(got), ""), `"gitRepos":1`) {
		t.Fatalf("reset: %s", got)
	}
	if out, err := run(b, "push", srv.URL+"/acme/svc", "main"); err != nil {
		t.Fatalf("push after reset: %v %s", err, out)
	}
	// Parallel first pushes into one new repo: both must succeed.
	errs := make(chan string, 2)
	for _, n := range []string{"p1", "p2"} {
		d := mk(n, n)
		go func() {
			out, err := run(d, "push", srv.URL+"/acme/race", "main:"+filepath.Base(d))
			if err != nil {
				errs <- out
				return
			}
			errs <- ""
		}()
	}
	for range 2 {
		if e := <-errs; e != "" {
			t.Errorf("parallel push: %s", e)
		}
	}
	if got := do(s, "DELETE", "/__admin/git", "").Body.String(); !strings.Contains(strings.Join(strings.Fields(got), ""), `"deleted":2`) {
		t.Errorf("delete git: %s", got)
	}
}
