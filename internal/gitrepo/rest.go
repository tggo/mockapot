package gitrepo

// GitHub REST over the bare repos of store mode, so a client that builds a
// commit through the API (octokit's createPullRequest, Backstage's
// publish:github:pull-request) leaves a real branch in the repo, and a read
// of contents returns what was pushed.
//
//	POST  .../git/blobs               {content, encoding}            → hash-object
//	POST  .../git/trees               {base_tree, tree: [...]}       → read-tree + update-index + write-tree
//	POST  .../git/commits             {message, tree, parents}       → commit-tree
//	POST  .../git/refs                {ref, sha}                     → update-ref (422 if it exists)
//	PATCH .../git/refs/heads/<b>      {sha, force}                   → update-ref (422 if not fast-forward)
//	GET   .../git/ref/<r>, .../git/refs/<r>
//	GET   .../git/commits/<sha>
//	GET   .../commits?sha=<ref>       newest first, per_page (default 30)
//	GET   .../git/trees/<ref>[?recursive=1]   tree of a branch, tag or sha (top level unless recursive)
//	GET   .../contents/<path>?ref=    file (base64, or the bytes for Accept: application/vnd.github.raw) or directory listing
//	GET   .../branches[/<b>], .../compare/<base>...<head>   (github.go)
//
// "..." is /repos/{owner}/{repo}, with or without the GHES /api/v3 prefix.
// Each call runs git commands on <root>/<owner>/<repo>.git; a write to a repo
// that does not exist yet creates it, as the first push does.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var restRoute = regexp.MustCompile(`^(/api/v3)?/repos/([^/]+)/([^/]+)/(git/blobs|git/trees|git/commits|git/refs|git/ref|commits|contents|branches|compare)(/.*)?$`)

// RESTResult is one answer: status and a JSON-able body.
type RESTResult struct {
	Status int
	Body   any
	Note   string // for the journal
	// RawType set: the answer is Raw sent as is with this Content-Type, not Body as JSON.
	RawType string
	Raw     []byte
}

// REST answers a GitHub git-data or contents call from the bare repo.
// ok=false when store mode is off or the path is not one of these calls.
func (h *Handler) REST(r *http.Request, body []byte) (res RESTResult, ok bool) {
	if h.Root == "" {
		return RESTResult{}, false
	}
	m := restRoute.FindStringSubmatch(r.URL.Path)
	// ".." never reaches a file path; compare's "base...head" is two revs,
	// each checked by object() like any other ref.
	if m == nil || strings.Contains(r.URL.Path, "..") && m[4] != "compare" {
		return RESTResult{}, false
	}
	owner, name, kind, rest := m[2], m[3], m[4], strings.TrimPrefix(m[5], "/")
	name = strings.TrimSuffix(name, ".git")
	if !nameRe.MatchString(owner) || !nameRe.MatchString(name) {
		return notFound("bad repo name " + owner + "/" + name), true
	}
	g := &gitCall{
		dir:  filepath.Join(h.Root, owner, name+".git"),
		base: "http://" + r.Host + m[1] + "/repos/" + owner + "/" + name,
	}
	method := r.Method
	if method == http.MethodHead { // HEAD is GET without a body (net/http drops it); clients probe files this way
		method = http.MethodGet
	}
	write := method == http.MethodPost || method == http.MethodPatch
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := os.Stat(g.dir); os.IsNotExist(err) {
		if !write {
			// Not pushed: not ours to answer. The stubs, the preset's rules
			// and the spec see the call, as in sink mode.
			return RESTResult{}, false
		}
		// Same as the first push in store(): a bare repo on branch main.
		if out, err := exec.Command("git", "init", "--bare", "-q", "-b", "main", g.dir).CombinedOutput(); err != nil {
			return fail(fmt.Errorf("git init: %s", out)), true
		}
		g.git(nil, "config", "http.receivepack", "true")
	}
	var in map[string]any
	if write && json.Unmarshal(body, &in) != nil {
		return unprocessable("Problems parsing JSON"), true
	}
	switch {
	case method == http.MethodPost && kind == "git/blobs" && rest == "":
		return g.blob(in), true
	case method == http.MethodPost && kind == "git/trees" && rest == "":
		return g.tree(in), true
	case method == http.MethodPost && kind == "git/commits" && rest == "":
		return g.commit(in), true
	case method == http.MethodPost && kind == "git/refs" && rest == "":
		return g.createRef(in), true
	case method == http.MethodPatch && kind == "git/refs" && rest != "":
		return g.updateRef("refs/"+rest, in), true
	case method == http.MethodGet && (kind == "git/ref" || kind == "git/refs") && rest != "":
		return g.getRef("refs/" + rest), true
	case method == http.MethodGet && kind == "git/trees" && rest != "":
		return g.getTree(rest, r.URL.Query().Has("recursive")), true
	case method == http.MethodGet && kind == "git/commits" && rest != "":
		return g.getCommit(rest), true
	case method == http.MethodGet && kind == "commits" && rest == "":
		return g.listCommits(r.URL.Query().Get("sha"), r.URL.Query().Get("per_page")), true
	case method == http.MethodGet && kind == "branches" && !strings.HasSuffix(rest, "/protection"):
		return g.branches(rest), true // .../protection is the preset's stub
	case method == http.MethodGet && kind == "compare" && rest != "":
		return g.compare(rest), true
	case method == http.MethodGet && kind == "contents":
		return g.contents(rest, r.URL.Query().Get("ref"), wantsRaw(r.Header.Get("Accept"))), true
	}
	return RESTResult{}, false // e.g. GET commits/{sha}: left to stubs
}

type gitCall struct {
	dir  string // the bare repo
	base string // http://host[/api/v3]/repos/owner/name, for url fields
	env  []string
}

// git runs one git command against the repo and returns trimmed stdout.
func (g *gitCall) git(stdin []byte, args ...string) (string, error) {
	out, err := g.gitRaw(stdin, args...)
	return strings.TrimSpace(out), err
}

// gitRaw is git without trimming the output (file contents keep their newlines).
func (g *gitCall) gitRaw(stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Env = append(append(os.Environ(), "GIT_DIR="+g.dir), g.env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// object returns the sha of rev when it names an object of the given type.
func (g *gitCall) object(rev, typ string) (string, bool) {
	if rev == "" || strings.HasPrefix(rev, "-") { // never let a client value be an option
		return "", false
	}
	sha, err := g.git(nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{"+typ+"}")
	return sha, err == nil && sha != ""
}

func (g *gitCall) blob(in map[string]any) RESTResult {
	content, ok := in["content"].(string)
	if !ok {
		return unprocessable("content is required")
	}
	data := []byte(content)
	if in["encoding"] == "base64" {
		var err error
		if data, err = base64.StdEncoding.DecodeString(content); err != nil {
			return unprocessable("content is not valid base64")
		}
	}
	sha, err := g.git(data, "hash-object", "-w", "--stdin")
	if err != nil {
		return fail(err)
	}
	return RESTResult{Status: 201, Note: "blob " + short(sha), Body: map[string]any{"sha": sha, "url": g.base + "/git/blobs/" + sha}}
}

// tree builds the new tree in a throwaway index: start from base_tree, then
// add, replace or (sha null) delete each path. Nested paths work as on GitHub.
func (g *gitCall) tree(in map[string]any) RESTResult {
	entries, ok := in["tree"].([]any)
	if !ok {
		return unprocessable("tree is required")
	}
	idx, err := os.CreateTemp("", "mockapot-index-*")
	if err != nil {
		return fail(err)
	}
	idx.Close()
	os.Remove(idx.Name()) // git wants to create the index itself
	defer os.Remove(idx.Name())
	g.env = []string{"GIT_INDEX_FILE=" + idx.Name()}
	defer func() { g.env = nil }()

	if bt, _ := in["base_tree"].(string); bt != "" {
		if !isSHA(bt) {
			return unprocessable("base_tree must be 40 hex characters")
		}
		if _, ok := g.object(bt, "tree"); !ok {
			return unprocessable("base_tree " + bt + " is not a tree in this repo")
		}
		if _, err := g.git(nil, "read-tree", bt); err != nil {
			return fail(err)
		}
	}
	// Paths go to git on stdin (update-index --index-info), never as
	// arguments, so a path cannot be read as an option.
	var lines bytes.Buffer
	for _, e := range entries {
		ent, _ := e.(map[string]any)
		p, _ := ent["path"].(string)
		mode, _ := ent["mode"].(string)
		if !validPath(p) {
			return unprocessable("tree entry with a bad path")
		}
		if mode == "" {
			mode = "100644"
		}
		want, ok := entryType[mode]
		if !ok {
			return unprocessable("tree entry " + p + ": mode must be 100644, 100755, 120000 or 160000")
		}
		sha, hasSha := ent["sha"]
		switch {
		case hasSha && sha == nil: // GitHub: sha null deletes the path
			fmt.Fprintf(&lines, "0 %s\t%s\n", zero, p)
			continue
		case ent["content"] != nil:
			c, _ := ent["content"].(string)
			s, err := g.git([]byte(c), "hash-object", "-w", "--stdin")
			if err != nil {
				return fail(err)
			}
			sha = s
		}
		s, _ := sha.(string)
		if !isSHA(s) {
			return unprocessable("tree entry " + p + ": sha must be 40 hex characters")
		}
		if want != "commit" { // a submodule commit need not be in this repo
			if _, ok := g.object(s, want); !ok {
				return unprocessable("tree entry " + p + ": " + s + " is not a " + want + " in this repo")
			}
		}
		fmt.Fprintf(&lines, "%s %s\t%s\n", mode, s, p)
	}
	if _, err := g.git(lines.Bytes(), "update-index", "--add", "--index-info"); err != nil {
		return unprocessable("tree: " + err.Error())
	}
	sha, err := g.git(nil, "write-tree")
	if err != nil {
		return fail(err)
	}
	g.env = nil
	return RESTResult{Status: 201, Note: "tree " + short(sha), Body: g.treeBody(sha, false)}
}

// treeBody lists the tree as GitHub does: path, mode, type, sha, size (blobs
// only), url. recursive walks the subtrees and lists them too.
func (g *gitCall) treeBody(sha string, recursive bool) map[string]any {
	args := []string{"ls-tree", "-l", "-z"}
	if recursive {
		args = append(args, "-r", "-t")
	}
	out, _ := g.git(nil, append(args, sha)...)
	list := []map[string]any{}
	for _, line := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta) // mode type sha size ("-" for a tree)
		e := map[string]any{"path": p, "mode": f[0], "type": f[1], "sha": f[2], "url": g.base + "/git/" + f[1] + "s/" + f[2]}
		if f[1] == "blob" {
			e["size"], _ = strconv.Atoi(f[3])
		}
		list = append(list, e)
	}
	return map[string]any{"sha": sha, "url": g.base + "/git/trees/" + sha, "tree": list, "truncated": false}
}

// getTree answers GET git/trees/<ref>: ref is a branch, tag, commit or tree sha.
func (g *gitCall) getTree(ref string, recursive bool) RESTResult {
	sha, ok := g.object(ref, "tree")
	if !ok {
		return notFound("no tree " + ref)
	}
	body := g.treeBody(sha, recursive)
	return RESTResult{Status: 200, Note: fmt.Sprintf("tree %s of %s, %d entries", short(sha), ref, len(body["tree"].([]map[string]any))), Body: body}
}

func (g *gitCall) commit(in map[string]any) RESTResult {
	msg, _ := in["message"].(string)
	tree, _ := in["tree"].(string)
	if msg == "" || tree == "" {
		return unprocessable("message and tree are required")
	}
	if _, ok := g.object(tree, "tree"); !isSHA(tree) || !ok {
		return unprocessable("tree " + tree + " is not in this repo")
	}
	args := []string{"commit-tree", tree, "-m", msg}
	parents, _ := in["parents"].([]any)
	for _, p := range parents {
		ps, _ := p.(string)
		if _, ok := g.object(ps, "commit"); !isSHA(ps) || !ok {
			return unprocessable("parent " + ps + " is not a commit in this repo")
		}
		args = append(args, "-p", ps)
	}
	for _, role := range []string{"author", "committer"} {
		if p, _ := in[role].(map[string]any); p != nil {
			if d, _ := p["date"].(string); d != "" {
				if _, err := time.Parse(time.RFC3339, d); err != nil {
					return unprocessable(role + ".date must be ISO 8601 (2026-08-01T12:00:00Z)")
				}
			}
		}
	}
	g.env = append(person("AUTHOR", in["author"]), person("COMMITTER", in["committer"])...)
	defer func() { g.env = nil }()
	sha, err := g.git(nil, args...)
	if err != nil { // inputs are checked; what git still refuses (a date before 1970) is the client's
		return unprocessable("commit: " + err.Error())
	}
	g.env = nil
	return RESTResult{Status: 201, Note: "commit " + short(sha), Body: g.commitBody(sha)}
}

// person turns an author/committer object into git's env; defaults otherwise.
func person(role string, v any) []string {
	p, _ := v.(map[string]any)
	name, _ := p["name"].(string)
	email, _ := p["email"].(string)
	date, _ := p["date"].(string)
	if name == "" {
		name = "mockapot"
	}
	if email == "" {
		email = "mockapot@localhost"
	}
	env := []string{"GIT_" + role + "_NAME=" + name, "GIT_" + role + "_EMAIL=" + email}
	if date != "" {
		env = append(env, "GIT_"+role+"_DATE="+date)
	}
	return env
}

func (g *gitCall) commitBody(sha string) map[string]any {
	out, _ := g.git(nil, "show", "-s", "--format=%T%n%P%n%an%n%ae%n%aI%n%cn%n%ce%n%cI%n%B", sha)
	f := strings.SplitN(out, "\n", 9)
	for len(f) < 9 {
		f = append(f, "")
	}
	parents := []map[string]any{}
	for _, p := range strings.Fields(f[1]) {
		parents = append(parents, map[string]any{"sha": p, "url": g.base + "/git/commits/" + p})
	}
	return map[string]any{
		"sha":       sha,
		"url":       g.base + "/git/commits/" + sha,
		"tree":      map[string]any{"sha": f[0], "url": g.base + "/git/trees/" + f[0]},
		"parents":   parents,
		"author":    map[string]any{"name": f[2], "email": f[3], "date": f[4]},
		"committer": map[string]any{"name": f[5], "email": f[6], "date": f[7]},
		"message":   strings.TrimSpace(f[8]),
	}
}

func (g *gitCall) refBody(ref, sha string) map[string]any {
	return map[string]any{
		"ref":    ref,
		"url":    g.base + "/git/" + ref,
		"object": map[string]any{"type": "commit", "sha": sha, "url": g.base + "/git/commits/" + sha},
	}
}

func (g *gitCall) createRef(in map[string]any) RESTResult {
	ref, _ := in["ref"].(string)
	sha, _ := in["sha"].(string)
	if !validRef(ref) {
		return unprocessable("ref must be refs/heads/<name> or refs/tags/<name>")
	}
	if _, ok := g.object(sha, "commit"); !isSHA(sha) || !ok {
		return unprocessable("Object does not exist")
	}
	if _, ok := g.object(ref, "object"); ok {
		return unprocessable("Reference already exists")
	}
	// Inputs are validated; what git still refuses (refs/heads/main/sub
	// next to refs/heads/main) is the client's to fix, as on GitHub.
	if _, err := g.git(nil, "update-ref", ref, sha); err != nil {
		return unprocessable("Reference cannot be created: " + err.Error())
	}
	return RESTResult{Status: 201, Note: "ref " + ref + " → " + short(sha), Body: g.refBody(ref, sha)}
}

func (g *gitCall) updateRef(ref string, in map[string]any) RESTResult {
	sha, _ := in["sha"].(string)
	force, _ := in["force"].(bool)
	if !validRef(ref) {
		return unprocessable("Reference does not exist")
	}
	old, ok := g.object(ref, "commit")
	if !ok {
		return unprocessable("Reference does not exist")
	}
	if _, ok := g.object(sha, "commit"); !ok {
		return unprocessable("Object does not exist")
	}
	if !force {
		if _, err := g.git(nil, "merge-base", "--is-ancestor", old, sha); err != nil {
			return unprocessable("Update is not a fast forward")
		}
	}
	// Inputs are validated; what git still refuses (refs/heads/main/sub
	// next to refs/heads/main) is the client's to fix, as on GitHub.
	if _, err := g.git(nil, "update-ref", ref, sha); err != nil {
		return unprocessable("Reference cannot be created: " + err.Error())
	}
	return RESTResult{Status: 200, Note: "ref " + ref + " → " + short(sha), Body: g.refBody(ref, sha)}
}

func (g *gitCall) getRef(ref string) RESTResult {
	sha, ok := g.object(ref, "commit")
	if !ok {
		return notFound("no ref " + ref)
	}
	return RESTResult{Status: 200, Note: "ref " + ref, Body: g.refBody(ref, sha)}
}

func (g *gitCall) getCommit(sha string) RESTResult {
	if _, ok := g.object(sha, "commit"); !ok {
		return notFound("no commit " + sha)
	}
	return RESTResult{Status: 200, Note: "commit " + short(sha), Body: g.commitBody(sha)}
}

// listCommits answers GET /commits?sha=<branch or sha>, newest first, in the
// shape of the REST commits list (sha, commit{message, tree, author}).
func (g *gitCall) listCommits(rev, perPage string) RESTResult {
	if rev == "" {
		rev = "HEAD"
	}
	tip, ok := g.object(rev, "commit")
	if !ok {
		return notFound("no commit " + rev)
	}
	n, err := strconv.Atoi(perPage)
	if err != nil || n <= 0 || n > 100 {
		n = 30
	}
	out, err := g.git(nil, "rev-list", "--max-count="+strconv.Itoa(n), tip)
	if err != nil {
		return fail(err)
	}
	list := []map[string]any{}
	for _, sha := range strings.Fields(out) {
		c := g.commitBody(sha)
		list = append(list, map[string]any{
			"sha":     sha,
			"url":     g.base + "/commits/" + sha,
			"commit":  map[string]any{"message": c["message"], "tree": c["tree"], "author": c["author"], "committer": c["committer"]},
			"parents": c["parents"],
		})
	}
	return RESTResult{Status: 200, Note: fmt.Sprintf("%d commits from %s", len(list), rev), Body: list}
}

// wantsRaw: the Accept header asks for the file bytes (GitHub's raw media
// types; .object and .html are not supported and get the JSON).
func wantsRaw(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt, _, _ := strings.Cut(part, ";")
		switch strings.ToLower(strings.TrimSpace(mt)) {
		case "application/vnd.github.raw", "application/vnd.github.v3.raw",
			"application/vnd.github.raw+json", "application/vnd.github.v3.raw+json":
			return true
		}
	}
	return false
}

// contents answers a file (base64, or the bytes when raw) or a directory
// listing at ref. A directory stays JSON even when raw is asked.
func (g *gitCall) contents(p, ref string, raw bool) RESTResult {
	if ref == "" {
		ref = "HEAD"
	}
	p = strings.Trim(p, "/")
	if _, ok := g.object(ref, "commit"); !ok {
		return notFound("no ref " + ref)
	}
	spec := ref + ":" + p // ref passed object() above, so it does not start with "-"
	typ, err := g.git(nil, "cat-file", "-t", spec)
	if err != nil {
		return notFound("no " + p + " at " + ref)
	}
	sha, _ := g.git(nil, "rev-parse", spec)
	if typ == "tree" {
		out, _ := g.git(nil, "ls-tree", "-l", spec)
		list := []map[string]any{}
		for _, line := range strings.Split(out, "\n") {
			meta, name, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			f := strings.Fields(meta) // mode type sha size
			t, size := "file", 0
			if f[1] == "tree" {
				t = "dir"
			} else {
				size, _ = strconv.Atoi(f[3])
			}
			list = append(list, g.entry(t, path.Join(p, name), f[2], size, ref))
		}
		return RESTResult{Status: 200, Note: "dir " + p + " at " + ref, Body: list}
	}
	cmd := exec.Command("git", "cat-file", "blob", sha)
	cmd.Env = append(os.Environ(), "GIT_DIR="+g.dir)
	data, err := cmd.Output()
	if err != nil {
		return fail(err)
	}
	if raw {
		return RESTResult{Status: 200, Note: "raw file " + p + " at " + ref, RawType: "application/vnd.github.raw; charset=utf-8", Raw: data}
	}
	e := g.entry("file", p, sha, len(data), ref)
	e["encoding"] = "base64"
	e["content"] = base64.StdEncoding.EncodeToString(data)
	return RESTResult{Status: 200, Note: "file " + p + " at " + ref, Body: e}
}

func (g *gitCall) entry(typ, p, sha string, size int, ref string) map[string]any {
	q := ""
	if ref != "HEAD" {
		q = "?ref=" + ref
	}
	return map[string]any{
		"type": typ, "name": path.Base(p), "path": p, "sha": sha, "size": size,
		"url": g.base + "/contents/" + p + q, "git_url": g.base + "/git/" + map[string]string{"file": "blobs", "dir": "trees"}[typ] + "/" + sha,
	}
}

// entryType is the object type each tree-entry mode must point at. Mode
// 040000 (a subtree by sha) is not supported: give the files instead.
var entryType = map[string]string{"100644": "blob", "100755": "blob", "120000": "blob", "160000": "commit"}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// nameRe is what GitHub allows in an owner or repo name; it also keeps the
// repo dir a plain child of the git root.
var nameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)

// validPath is a tree path git would store: relative, no empty, "." or ".."
// parts, nothing inside .git.
func validPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.ContainsAny(p, "\x00\n\r") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func isSHA(s string) bool { return shaRe.MatchString(s) }

// validRef accepts refs/heads/<name> and refs/tags/<name> that git itself
// accepts (git check-ref-format rules, checked without running git).
func validRef(ref string) bool {
	name, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		name, ok = strings.CutPrefix(ref, "refs/tags/")
	}
	if !ok || name == "" || len(ref) > 255 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") ||
		strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || strings.ContainsRune(" ~^:?*[\\", c) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func notFound(note string) RESTResult {
	return RESTResult{Status: 404, Note: note, Body: map[string]any{"message": "Not Found", "documentation_url": "https://docs.github.com/rest"}}
}

func unprocessable(msg string) RESTResult {
	return RESTResult{Status: 422, Note: msg, Body: map[string]any{"message": msg, "documentation_url": "https://docs.github.com/rest/git"}}
}

func fail(err error) RESTResult {
	return RESTResult{Status: 500, Note: err.Error(), Body: map[string]any{"message": "mockapot: " + err.Error()}}
}
