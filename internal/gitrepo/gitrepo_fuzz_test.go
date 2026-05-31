package gitrepo

import (
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// inside reports whether joining parts under root and cleaning stays strictly
// inside root: no "..", no absolute reset, no root itself.
func inside(root string, parts ...string) bool {
	joined := filepath.Join(append([]string{root}, parts...)...)
	rel, err := filepath.Rel(root, joined)
	if err != nil || rel == "." || filepath.IsAbs(rel) {
		return false
	}
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == ".." {
			return false
		}
	}
	return true
}

// FuzzValidInputs: whatever validRef, validPath and nameRe accept stays under
// the repo root when joined to it and cleaned. An escape is a security bug:
// these strings come from request bodies and URLs and reach the filesystem
// and git's command line.
func FuzzValidInputs(f *testing.F) {
	for _, s := range []string{
		"refs/heads/main", "refs/heads/feature/x", "refs/tags/v1.0.0", "refs/heads/..", "refs/heads/a/../b", "refs/heads/-x",
		"refs/heads/a.lock", "refs/heads//x", "refs/heads/a b", "/etc/passwd", "../x", "a/b/c.txt", ".github/workflows/ci.yml",
		"a/./b", "a//b", "a/.git/config", "A/.GIT/x", "octocat", "my-repo.git", "..", ".hidden", "_x", "a\\..\\b", "a/..\\b",
		"refs/heads/\x00", "refs/heads/é", "refs/heads/a@{1}", "~root", "C:\\x", "//host/share", "a/b/",
	} {
		f.Add(s)
	}
	root := filepath.Join(f.TempDir(), "root")
	f.Fuzz(func(t *testing.T, s string) {
		if validRef(s) && !inside(root, filepath.FromSlash(s)) {
			t.Fatalf("validRef accepted %q, which leaves the root", s)
		}
		if validPath(s) && !inside(root, filepath.FromSlash(s)) {
			t.Fatalf("validPath accepted %q, which leaves the root", s)
		}
		if nameRe.MatchString(s) && !inside(root, s, s+".git") {
			t.Fatalf("nameRe accepted %q, which leaves the root", s)
		}
		// A git ref never starts a path component with "." and a tree path
		// never holds .git: both are what keeps hooks and config unreachable.
		if validPath(s) {
			for _, seg := range strings.Split(s, "/") {
				if strings.EqualFold(seg, ".git") {
					t.Fatalf("validPath accepted %q with a .git component", s)
				}
			}
		}
	})
}

// FuzzRepoRoute: the repo directory the smart-HTTP route names (and the REST
// route's owner/name) stays under the root, for any URL path.
func FuzzRepoRoute(f *testing.F) {
	for _, s := range []string{
		"/octocat/hello.git/info/refs", "/octocat/hello/git-receive-pack", "/o/r.git/git-upload-pack", "/../x/info/refs",
		"//etc/x/info/refs", "/a/b/c/d/info/refs", "/a/%2e%2e/b/info/refs", "/ /info/refs", "/a\\..\\b/info/refs",
		"/repos/o/r/git/refs", "/api/v3/repos/o/r.git/branches/main", "/repos/../r/commits", "/repos/./r/commits",
	} {
		f.Add(s, "git-receive-pack")
	}
	root := filepath.Join(f.TempDir(), "root")
	h := &Handler{Root: root}
	f.Fuzz(func(t *testing.T, p, svc string) {
		r := &http.Request{Method: "GET", URL: &url.URL{Path: p, RawQuery: "service=" + url.QueryEscape(svc)}, Header: http.Header{}, Host: "h"}
		if repo, _, ok := Repo(r); ok && !inside(root, filepath.FromSlash(repo)) {
			t.Fatalf("path %q → repo %q, which leaves the root", p, repo)
		}
		if m := restRoute.FindStringSubmatch(p); m != nil && !strings.Contains(p, "..") {
			owner, name := m[2], strings.TrimSuffix(m[3], ".git")
			if nameRe.MatchString(owner) && nameRe.MatchString(name) && !inside(root, owner, name+".git") {
				t.Fatalf("REST path %q → %s/%s, which leaves the root", p, owner, name)
			}
		}
		h.REST(r, nil) // Root does not exist: must answer, not panic
	})
}
