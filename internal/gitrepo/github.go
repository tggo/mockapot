package gitrepo

// GitHub answers that come from the pushed repo rather than from a rule:
//
//	GET .../branches, .../branches/<b>       refs/heads with their tips
//	GET .../compare/<base>...<head>          ahead/behind, commits, files
//
// and helpers for the server's GitHub glue (PR head/base sha, refs checks,
// PR files, generating a repo from a template).

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Git is one existing bare repo of store mode.
type Git struct{ g *gitCall }

// Repo opens owner/name when store mode is on and the repo exists; nil otherwise
// (sink mode, nothing pushed yet), so callers skip git checks.
func (h *Handler) Repo(owner, name string) *Git {
	name = strings.TrimSuffix(name, ".git")
	if h == nil || h.Root == "" || !nameRe.MatchString(owner) || !nameRe.MatchString(name) {
		return nil
	}
	dir := filepath.Join(h.Root, owner, name+".git")
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	return &Git{&gitCall{dir: dir}}
}

// Tip is the commit a branch points at.
func (x *Git) Tip(branch string) (string, bool) {
	if !validRef("refs/heads/" + branch) {
		return "", false
	}
	return x.g.object("refs/heads/"+branch, "commit")
}

// Default is the branch HEAD names ("main" for a repo made by a push here).
// When that branch does not exist (a repo whose first push was another branch,
// HEAD still unborn on main) HEAD is moved to the earliest pushed branch.
func (x *Git) Default() string {
	b, err := x.g.git(nil, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "main"
	}
	if _, ok := x.Tip(b); ok {
		return b
	}
	out, err := x.g.git(nil, "for-each-ref", "--sort=creatordate", "--count=1", "--format=%(refname:short)", "refs/heads/")
	if err != nil || out == "" || x.SetDefault(out) != nil {
		return b
	}
	return out
}

// SetDefault points HEAD at a branch that exists.
func (x *Git) SetDefault(branch string) error {
	if _, ok := x.Tip(branch); !ok {
		return fmt.Errorf("no branch %s", branch)
	}
	_, err := x.g.git(nil, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	return err
}

// HasFile: path exists as a file at ref (a branch, tag or sha).
func (x *Git) HasFile(ref, path string) bool {
	if !validPath(path) {
		return false
	}
	c, ok := x.g.object(ref, "commit")
	if !ok {
		return false
	}
	_, ok = x.g.blobAt(c, path)
	return ok
}

// Blob is the file at path on ref (a branch, "HEAD", a tag or a sha): its blob
// sha and text. ok is false when the ref or the file is missing.
func (x *Git) Blob(ref, path string) (sha, text string, ok bool) {
	if !validPath(path) {
		return "", "", false
	}
	c, ok := x.g.object(ref, "commit")
	if !ok {
		return "", "", false
	}
	if sha, ok = x.g.blobAt(c, path); !ok {
		return "", "", false
	}
	text, err := x.g.gitRaw(nil, "cat-file", "blob", sha)
	return sha, text, err == nil
}

// blobAt is the blob sha of path in commit (a verified sha). Not object():
// --end-of-options breaks "<rev>:<path>" specs, and both parts are checked.
func (g *gitCall) blobAt(commit, path string) (string, bool) {
	if !isSHA(commit) || !validPath(path) {
		return "", false
	}
	sha, err := g.git(nil, "rev-parse", "--verify", "--quiet", commit+":"+path)
	return sha, err == nil && sha != ""
}

// Files is GitHub's PR files list: what head changes against its merge base
// with base.
func (x *Git) Files(base, head string) ([]map[string]any, error) {
	b, ok1 := x.g.object(base, "commit")
	h, ok2 := x.g.object(head, "commit")
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("no commit %s or %s", base, head)
	}
	return x.g.diffFiles(b+"..."+h, h)
}

// diffFiles lists the files of a diff range with GitHub's fields.
func (g *gitCall) diffFiles(rng, head string) ([]map[string]any, error) {
	// core.quotepath=false: non-ASCII names as they are, not "\303\251..."
	ns, err := g.git(nil, "-c", "core.quotepath=false", "diff", "--name-status", "--no-renames", rng)
	if err != nil {
		return nil, err
	}
	num, err := g.git(nil, "-c", "core.quotepath=false", "diff", "--numstat", "--no-renames", rng)
	if err != nil {
		return nil, err
	}
	counts := map[string][2]int{}
	for _, line := range strings.Split(num, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) == 3 {
			a, _ := strconv.Atoi(f[0]) // "-" for binary files: 0
			d, _ := strconv.Atoi(f[1])
			counts[f[2]] = [2]int{a, d}
		}
	}
	status := map[string]string{"A": "added", "M": "modified", "D": "removed", "T": "changed"}
	out := []map[string]any{}
	for _, line := range strings.Split(ns, "\n") {
		st, name, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		c := counts[name]
		sha := ""
		if st != "D" {
			sha, _ = g.blobAt(head, name)
		}
		s := status[st[:1]]
		if s == "" {
			s = "modified"
		}
		out = append(out, map[string]any{"sha": sha, "filename": name, "status": s,
			"additions": c[0], "deletions": c[1], "changes": c[0] + c[1]})
	}
	return out, nil
}

// branches answers GET .../branches and .../branches/<b>.
func (g *gitCall) branches(name string) RESTResult {
	if name == "" {
		out, err := g.git(nil, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads/")
		if err != nil {
			return fail(err)
		}
		list := []map[string]any{}
		for _, line := range strings.Split(out, "\n") {
			if b, sha, ok := strings.Cut(line, " "); ok {
				list = append(list, map[string]any{"name": b, "protected": false,
					"commit": map[string]any{"sha": sha, "url": g.base + "/commits/" + sha}})
			}
		}
		return RESTResult{Status: 200, Body: list, Note: fmt.Sprintf("%d branches", len(list))}
	}
	if !validRef("refs/heads/" + name) {
		return notFound("Branch not found")
	}
	sha, ok := g.object("refs/heads/"+name, "commit")
	if !ok {
		return notFound("Branch not found")
	}
	c := g.commitBody(sha)
	return RESTResult{Status: 200, Note: "branch " + name, Body: map[string]any{
		"name": name, "protected": false,
		"commit": map[string]any{"sha": sha, "url": g.base + "/commits/" + sha, "parents": c["parents"],
			"commit": map[string]any{"message": c["message"], "tree": c["tree"], "author": c["author"], "committer": c["committer"]}},
		"_links": map[string]any{"self": g.base + "/branches/" + name},
	}}
}

// compare answers GET .../compare/<base>...<head>. A side may be
// "owner:branch" (a fork); only the branch is used.
func (g *gitCall) compare(spec string) RESTResult {
	spec, _ = url.PathUnescape(spec)
	a, b, ok := strings.Cut(spec, "...")
	if !ok {
		return notFound("Not Found")
	}
	side := func(s string) string {
		if _, after, ok := strings.Cut(s, ":"); ok {
			return after
		}
		return s
	}
	base, ok1 := g.object(side(a), "commit")
	head, ok2 := g.object(side(b), "commit")
	if !ok1 || !ok2 {
		return notFound("Not Found")
	}
	mb, err := g.git(nil, "merge-base", base, head)
	if err != nil {
		mb = "" // unrelated histories
	}
	count := func(rng string) int {
		n, _ := g.git(nil, "rev-list", "--count", rng)
		v, _ := strconv.Atoi(n)
		return v
	}
	ahead, behind := count(base+".."+head), count(head+".."+base)
	status := "diverged"
	switch {
	case ahead == 0 && behind == 0:
		status = "identical"
	case behind == 0:
		status = "ahead"
	case ahead == 0:
		status = "behind"
	}
	revs, _ := g.git(nil, "rev-list", "--reverse", "--max-count=250", base+".."+head)
	commits := []map[string]any{}
	for _, sha := range strings.Fields(revs) {
		c := g.commitBody(sha)
		commits = append(commits, map[string]any{"sha": sha, "url": g.base + "/commits/" + sha, "parents": c["parents"],
			"commit": map[string]any{"message": c["message"], "tree": c["tree"], "author": c["author"], "committer": c["committer"]}})
	}
	files := []map[string]any{}
	if mb != "" {
		files, _ = g.diffFiles(base+"..."+head, head)
	}
	commitOf := func(sha string) map[string]any {
		if sha == "" {
			return nil
		}
		return map[string]any{"sha": sha, "url": g.base + "/commits/" + sha}
	}
	return RESTResult{Status: 200, Note: fmt.Sprintf("%s: +%d -%d", status, ahead, behind), Body: map[string]any{
		"url": g.base + "/compare/" + spec, "status": status, "ahead_by": ahead, "behind_by": behind,
		"total_commits": ahead, "base_commit": commitOf(base), "merge_base_commit": commitOf(mb),
		"commits": commits, "files": files,
	}}
}

// Generate copies the template repo into owner/name: only its default branch
// unless allBranches. ok=false (no error) when the template has no repo here.
func (h *Handler) Generate(tOwner, tName, owner, name string, allBranches bool) (bool, error) {
	src := h.Repo(tOwner, tName)
	if src == nil || !nameRe.MatchString(owner) || !nameRe.MatchString(strings.TrimSuffix(name, ".git")) {
		return false, nil
	}
	dst := filepath.Join(h.Root, owner, strings.TrimSuffix(name, ".git")+".git")
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := os.Stat(dst); err == nil {
		return false, fmt.Errorf("repo %s/%s exists", owner, name)
	}
	args := []string{"clone", "--bare", "-q", "--no-local"}
	if !allBranches {
		args = append(args, "--single-branch")
	}
	args = append(args, "--", src.g.dir, dst)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return false, fmt.Errorf("git clone: %s", out)
	}
	g := &gitCall{dir: dst}
	g.git(nil, "remote", "remove", "origin")
	g.git(nil, "config", "http.receivepack", "true")
	return true, nil
}
