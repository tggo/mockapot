// Package gitrepo answers git smart-HTTP so a client can `git push` to the mock.
//
// Two modes:
//   - sink (default): no git binary needed. It advertises an empty repository,
//     reads the ref commands of a push, ignores the pack and answers a correct
//     report-status ("ok" for every ref), with side-band when asked.
//   - store: the request goes to `git http-backend` (CGI), into a bare repo
//     <root>/<owner>/<repo>.git created on first use. Push and clone both work
//     and the pushed history can be read with `git log`.
package gitrepo

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// route matches /<repo path>[.git]/info/refs and /<repo path>[.git]/git-(receive|upload)-pack.
// The ".git" suffix is optional, as on GitHub: clients often push to the
// html_url. The endpoints themselves are unambiguous.
var route = regexp.MustCompile(`^/(.+?)/(info/refs|git-receive-pack|git-upload-pack)$`)

// Repo returns the repository path ("owner/name.git") and the git endpoint,
// or ok=false when the request is not git smart-HTTP.
func Repo(r *http.Request) (repo, endpoint string, ok bool) {
	m := route.FindStringSubmatch(r.URL.Path)
	if m == nil || strings.Contains(m[1], "..") {
		return "", "", false
	}
	if m[2] == "info/refs" {
		svc := r.URL.Query().Get("service")
		if svc != "git-receive-pack" && svc != "git-upload-pack" {
			return "", "", false // dumb HTTP is not supported
		}
	}
	repo = m[1]
	if !strings.HasSuffix(repo, ".git") {
		repo += ".git" // one bare repo on disk for both spellings
	}
	return repo, m[2], true
}

// Handler serves git smart-HTTP. Root "" means sink mode.
type Handler struct {
	Root string // where bare repos live in store mode

	mu sync.Mutex // serialises creating and deleting bare repos
}

// List returns the bare repos in store mode ("owner/name.git"), sorted.
func (h *Handler) List() []string {
	out := []string{}
	if h.Root == "" {
		return out
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	filepath.WalkDir(h.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || !strings.HasSuffix(p, ".git") {
			return nil
		}
		rel, _ := filepath.Rel(h.Root, p)
		out = append(out, filepath.ToSlash(rel))
		return filepath.SkipDir
	})
	sort.Strings(out)
	return out
}

// Reset deletes every bare repo, so a rerun can push the same names again
// without non-fast-forward. It returns how many were deleted.
func (h *Handler) Reset() (int, error) {
	repos := h.List()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range repos {
		if err := os.RemoveAll(filepath.Join(h.Root, filepath.FromSlash(r))); err != nil {
			return 0, err
		}
	}
	return len(repos), nil
}

// Serve answers one git request and returns a short note for the journal.
func (h *Handler) Serve(w http.ResponseWriter, r *http.Request, body []byte) (string, error) {
	repo, endpoint, _ := Repo(r)
	if h.Root != "" {
		push := endpoint == "git-receive-pack" || r.URL.Query().Get("service") == "git-receive-pack"
		return h.store(w, r, body, repo, push)
	}
	return sink(w, r, body, endpoint)
}

// ---------- sink ----------

const zero = "0000000000000000000000000000000000000000"

func sink(w http.ResponseWriter, r *http.Request, body []byte, endpoint string) (string, error) {
	svc := r.URL.Query().Get("service")
	if endpoint == "git-upload-pack" {
		// Never reached by a client: an empty repo advertises nothing to fetch.
		http.Error(w, "mockapot: fetch needs -git-store (sink mode keeps nothing)", http.StatusForbidden)
		return "upload-pack refused in sink mode", nil
	}
	if endpoint == "info/refs" {
		// Both services see an empty repo: push creates refs, clone gets an empty repo.
		w.Header().Set("Content-Type", "application/x-"+svc+"-advertisement")
		w.Header().Set("Cache-Control", "no-cache")
		caps := "report-status side-band-64k delete-refs ofs-delta agent=mockapot"
		if svc == "git-upload-pack" {
			caps = "side-band-64k ofs-delta agent=mockapot"
		}
		var b bytes.Buffer
		b.WriteString(pkt("# service=" + svc + "\n"))
		b.WriteString("0000")
		b.WriteString(pkt(zero + " capabilities^{}\x00" + caps + "\n"))
		b.WriteString("0000")
		_, err := w.Write(b.Bytes())
		return "sink: advertised empty repo (" + svc + ")", err
	}

	cmds, caps, err := readCommands(r, body)
	if err != nil {
		http.Error(w, "mockapot: "+err.Error(), http.StatusBadRequest)
		return "", err
	}
	var rep bytes.Buffer
	rep.WriteString(pkt("unpack ok\n"))
	for _, c := range cmds {
		rep.WriteString(pkt("ok " + c.ref + "\n"))
	}
	rep.WriteString("0000")

	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	out := rep.Bytes()
	if strings.Contains(caps, "side-band") {
		// Report-status goes in band 1, then a flush ends the stream.
		var sb bytes.Buffer
		sb.WriteString(pkt("\x01" + string(out)))
		sb.WriteString("0000")
		out = sb.Bytes()
	}
	_, err = w.Write(out)
	return "sink: " + describe(cmds) + fmt.Sprintf(", pack %d B discarded", len(body)), err
}

type command struct{ old, new, ref string }

// readCommands parses the pkt-lines before the pack: "<old> <new> <ref>\0caps" ... 0000.
func readCommands(r *http.Request, body []byte) ([]command, string, error) {
	var rd io.Reader = bytes.NewReader(body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(rd)
		if err != nil {
			return nil, "", fmt.Errorf("gzip body: %w", err)
		}
		rd = z
	}
	br := bufio.NewReader(rd)
	var cmds []command
	caps := ""
	for {
		var n int
		hdr := make([]byte, 4)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return nil, "", fmt.Errorf("pkt-line header: %w", err)
		}
		if _, err := fmt.Sscanf(string(hdr), "%04x", &n); err != nil {
			return nil, "", fmt.Errorf("pkt-line header %q", hdr)
		}
		if n == 0 {
			break // flush: the pack follows
		}
		if n < 4 {
			return nil, "", fmt.Errorf("pkt-line length %d", n)
		}
		line := make([]byte, n-4)
		if _, err := io.ReadFull(br, line); err != nil {
			return nil, "", fmt.Errorf("pkt-line: %w", err)
		}
		s := strings.TrimSuffix(string(line), "\n")
		if i := strings.IndexByte(s, 0); i >= 0 {
			s, caps = s[:i], s[i+1:]
		}
		f := strings.Fields(s)
		if len(f) != 3 {
			return nil, "", fmt.Errorf("bad command %q", s)
		}
		cmds = append(cmds, command{f[0], f[1], f[2]})
	}
	return cmds, caps, nil
}

func describe(cmds []command) string {
	parts := make([]string, len(cmds))
	for i, c := range cmds {
		parts[i] = c.ref + " → " + short(c.new)
		if c.new == zero {
			parts[i] = "delete " + c.ref
		}
	}
	return strings.Join(parts, ", ")
}

func short(id string) string {
	if len(id) > 7 {
		return id[:7]
	}
	return id
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// ---------- store ----------

func (h *Handler) store(w http.ResponseWriter, r *http.Request, body []byte, repo string, push bool) (string, error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, "mockapot: -git-store needs git on PATH", http.StatusInternalServerError)
		return "", err
	}
	dir := filepath.Join(h.Root, filepath.FromSlash(repo))
	h.mu.Lock() // two first pushes must not both run git init on one dir
	defer h.mu.Unlock()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if !push {
			http.Error(w, "mockapot: repository not found (push to it first)", http.StatusNotFound)
			return "store: no repo " + repo, nil
		}
		// First push creates the repo, as GitHub would after "create repo".
		if out, err := exec.Command(gitBin, "init", "--bare", "-q", "-b", "main", dir).CombinedOutput(); err != nil {
			http.Error(w, "mockapot: git init: "+string(out), http.StatusInternalServerError)
			return "", fmt.Errorf("git init %s: %s", dir, out)
		}
		exec.Command(gitBin, "-C", dir, "config", "http.receivepack", "true").Run()
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// http-backend finds the repo from the path: give it the .git spelling.
	_, endpoint, _ := Repo(r)
	r.URL.Path = "/" + repo + "/" + endpoint
	cg := &cgi.Handler{
		Path: gitBin,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + h.Root,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=mockapot", // http-backend refuses pushes from anonymous users
		},
	}
	cg.ServeHTTP(w, r)
	return "store: " + dir, nil
}
