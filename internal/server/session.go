package server

// Sessions keep the mock's state on disk under a name, so a restart (new
// -addr, new binary, kill) loses nothing, and named seeds give a clean start
// without re-running setup scripts.
//
//	<dir>/sessions/<id>/state/resources.state.json   resource records, written on every change
//	<dir>/sessions/<id>/git/                         the session's -git-store bare repos
//	<dir>/sessions/<id>/events.jsonl                 append-only: every change, in order, with its time
//	<dir>/sessions/<id>/session.json                 {seed, created}
//	<dir>/seeds/<name>/{state,git}/                  a saved starting point
//
// A restart restores the state from the saved files, not by replaying
// events.jsonl: a replay would make new uuids, shas and times, while the
// files are exactly what the clients saw. events.jsonl is the record of how
// the state got there (what to look at when a test went wrong).
//
// Switching sessions waits for the requests in flight: every request holds
// mu for reading, a switch holds it for writing.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tggo/mockapot/internal/gitrepo"
)

type Sessions struct {
	Dir string // the mocks dir

	mu     sync.RWMutex
	active string
	seed   string
	logMu  sync.Mutex
	events *os.File
}

type sessionInfo struct {
	ID      string    `json:"id"`
	Seed    string    `json:"seed,omitempty"`
	Created time.Time `json:"created"`
	Events  int       `json:"events"`
	Active  bool      `json:"active,omitempty"`
}

// event is one line of events.jsonl.
type event struct {
	Time   time.Time `json:"time"`
	Method string    `json:"method"`
	URI    string    `json:"uri"`
	Status int       `json:"status"`
	Source string    `json:"source"` // state (a resource rule or the GitHub glue) or git
	Rule   string    `json:"rule,omitempty"`
	Note   string    `json:"note,omitempty"`
}

var sessionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var errExists = errors.New("exists")

func (ss *Sessions) sessionDir(id string) string { return filepath.Join(ss.Dir, "sessions", id) }
func (ss *Sessions) seedDir(name string) string  { return filepath.Join(ss.Dir, "seeds", name) }

// tmpDir is where a session or seed is built before it gets its name. It
// starts with a dot, so it can never be a valid id ("s1.new" is one) and
// list/PruneAuto never see it.
func (ss *Sessions) tmpDir(kind, id, suffix string) string {
	return filepath.Join(ss.Dir, kind, ".tmp-"+id+"-"+suffix)
}

// Open makes the session if it is not there (from seed when one is named;
// empty without) and switches to it. For a session that exists, seed is
// ignored: its own state wins.
func (s *Server) OpenSession(id, seed string) (created bool, err error) {
	ss := s.Sessions
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if _, err := os.Stat(ss.sessionDir(id)); os.IsNotExist(err) {
		if err := ss.create(id, seed); err != nil {
			return false, err
		}
		created = true
	}
	return created, s.use(id)
}

// create makes <dir>/sessions/<id> from seed (or empty). Caller holds mu.
func (ss *Sessions) create(id, seed string) error {
	if !sessionName.MatchString(id) {
		return fmt.Errorf("session id %q: letters, digits, . _ - only", id)
	}
	if seed != "" && !sessionName.MatchString(seed) {
		return fmt.Errorf("seed name %q: letters, digits, . _ - only", seed)
	}
	dir := ss.sessionDir(id)
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("session %s %w", id, errExists)
	}
	tmp := ss.tmpDir("sessions", id, "new")
	os.RemoveAll(tmp)
	if seed != "" {
		src := ss.seedDir(seed)
		if _, err := os.Stat(src); err != nil {
			return fmt.Errorf("no seed %s (save one with POST /__admin/sessions/{id}/snapshot)", seed)
		}
		if err := os.CopyFS(tmp, os.DirFS(src)); err != nil {
			os.RemoveAll(tmp)
			return fmt.Errorf("copy seed %s: %w", seed, err)
		}
	}
	for _, d := range []string{"state", "git"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0o755); err != nil {
			return err
		}
	}
	meta, _ := json.MarshalIndent(map[string]any{"seed": seed, "created": time.Now().UTC()}, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "session.json"), meta, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dir) // a half-copied session is never seen under its name
}

// use points the resource store, git-store and event log at session id. Caller holds mu.
func (s *Server) use(id string) error {
	ss := s.Sessions
	dir := ss.sessionDir(id)
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	ss.logMu.Lock()
	if ss.events != nil {
		ss.events.Close()
	}
	ss.events = f
	ss.logMu.Unlock()
	if s.Res != nil {
		s.Res.UseState(filepath.Join(dir, "state"))
	}
	if s.Git == nil {
		s.Git = &gitrepo.Handler{}
	}
	s.Git.Root, _ = filepath.Abs(filepath.Join(dir, "git"))
	ss.active, ss.seed = id, readSeed(dir)
	return nil
}

func readSeed(dir string) string {
	var m struct{ Seed string }
	b, _ := os.ReadFile(filepath.Join(dir, "session.json"))
	json.Unmarshal(b, &m)
	return m.Seed
}

// logEvent appends a change to the active session's events.jsonl: a call
// that is not a read and that a rule, the glue or git-store answered with < 400.
func (s *Server) logEvent(r *http.Request, start time.Time, status int, out *outcome) {
	ss := s.Sessions
	if ss == nil || status >= 400 || r.Method == http.MethodGet || r.Method == http.MethodHead ||
		out.source != "state" && out.source != "git" || strings.HasSuffix(r.URL.Path, "/git-upload-pack") { // a fetch reads
		return
	}
	b, _ := json.Marshal(event{Time: start.UTC(), Method: r.Method, URI: r.URL.RequestURI(), Status: status,
		Source: out.source, Rule: out.mapping, Note: out.detail})
	ss.logMu.Lock()
	defer ss.logMu.Unlock()
	if ss.events != nil {
		ss.events.Write(append(b, '\n'))
	}
}

// list answers GET /__admin/sessions. ServeHTTP already holds mu for reading
// (taking it again here would deadlock behind a waiting writer).
func (ss *Sessions) list() map[string]any {
	sessions := []sessionInfo{}
	ents, _ := os.ReadDir(filepath.Join(ss.Dir, "sessions"))
	for _, e := range ents {
		if !e.IsDir() || !sessionName.MatchString(e.Name()) { // temp dirs start with "." and never match
			continue
		}
		dir := ss.sessionDir(e.Name())
		var meta struct {
			Seed    string
			Created time.Time
		}
		b, _ := os.ReadFile(filepath.Join(dir, "session.json"))
		json.Unmarshal(b, &meta)
		n := 0
		if ev, err := os.ReadFile(filepath.Join(dir, "events.jsonl")); err == nil {
			for _, c := range ev {
				if c == '\n' {
					n++
				}
			}
		}
		sessions = append(sessions, sessionInfo{ID: e.Name(), Seed: meta.Seed, Created: meta.Created, Events: n, Active: e.Name() == ss.active})
	}
	seeds := []string{}
	ents, _ = os.ReadDir(filepath.Join(ss.Dir, "seeds"))
	for _, e := range ents {
		if e.IsDir() && sessionName.MatchString(e.Name()) {
			seeds = append(seeds, e.Name())
		}
	}
	sort.Strings(seeds)
	return map[string]any{"active": ss.active, "seed": ss.seed, "sessions": sessions, "seeds": seeds}
}

// snapshot saves session id's state and git as seed name. replace drops a
// seed of that name first.
func (ss *Sessions) snapshot(id, name string, replace bool) error {
	ss.mu.Lock() // no change lands halfway through the copy
	defer ss.mu.Unlock()
	if !sessionName.MatchString(name) {
		return fmt.Errorf("seed name %q: letters, digits, . _ - only", name)
	}
	if !sessionName.MatchString(id) {
		return fmt.Errorf("session id %q: letters, digits, . _ - only", id)
	}
	src := ss.sessionDir(id)
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("no session %s", id)
	}
	dst := ss.seedDir(name)
	if _, err := os.Stat(dst); err == nil && !replace {
		return fmt.Errorf("seed %s %w (add ?replace=true)", name, errExists)
	}
	tmp := ss.tmpDir("seeds", name, "new")
	os.RemoveAll(tmp)
	for _, d := range []string{"state", "git"} {
		if err := os.CopyFS(filepath.Join(tmp, d), os.DirFS(filepath.Join(src, d))); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	os.RemoveAll(dst)
	return os.Rename(tmp, dst)
}

// sessionRoutes adds the /__admin/sessions API.
func (s *Server) sessionRoutes(mux *http.ServeMux) {
	off := func(w http.ResponseWriter) bool {
		if s.Sessions == nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "sessions are off: start with -session <id>"})
			return true
		}
		return false
	}
	fail := func(w http.ResponseWriter, err error) {
		st := http.StatusBadRequest
		if errors.Is(err, errExists) {
			st = http.StatusConflict
		}
		writeJSON(w, st, map[string]string{"error": err.Error()})
	}
	mux.HandleFunc("GET /__admin/sessions", func(w http.ResponseWriter, r *http.Request) {
		if s.Sessions == nil {
			writeJSON(w, 200, map[string]any{"active": "", "sessions": []any{}, "seeds": []any{}})
			return
		}
		writeJSON(w, 200, s.Sessions.list())
	})
	// a new session (from a seed or empty), made active
	mux.HandleFunc("POST /__admin/sessions", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		var in struct {
			SessionID string `json:"session_id"`
			Seed      string `json:"seed"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.SessionID == "" {
			in.SessionID = time.Now().UTC().Format("20060102-150405")
		}
		ss := s.Sessions
		ss.mu.Lock()
		defer ss.mu.Unlock()
		if err := ss.create(in.SessionID, in.Seed); err != nil {
			fail(w, err)
			return
		}
		if err := s.use(in.SessionID); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 201, map[string]string{"active": in.SessionID, "seed": in.Seed})
	})
	mux.HandleFunc("POST /__admin/sessions/{id}/switch", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		id := r.PathValue("id")
		ss := s.Sessions
		ss.mu.Lock()
		defer ss.mu.Unlock()
		if _, err := os.Stat(ss.sessionDir(id)); !sessionName.MatchString(id) || err != nil {
			writeJSON(w, 404, map[string]string{"error": "no session " + id})
			return
		}
		if err := s.use(id); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{"active": id, "seed": ss.seed})
	})
	// the active session back to its seed (or empty): same id, events start over
	mux.HandleFunc("POST /__admin/sessions/reset", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		ss := s.Sessions
		ss.mu.Lock()
		defer ss.mu.Unlock()
		id, seed := ss.active, ss.seed
		old := ss.tmpDir("sessions", id, "old")
		os.RemoveAll(old)
		if err := os.Rename(ss.sessionDir(id), old); err != nil {
			fail(w, err)
			return
		}
		if err := ss.create(id, seed); err != nil {
			os.Rename(old, ss.sessionDir(id)) // keep what was there
			fail(w, err)
			return
		}
		os.RemoveAll(old)
		if err := s.use(id); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{"active": id, "seed": seed})
	})
	mux.HandleFunc("POST /__admin/sessions/{id}/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		var in struct {
			Seed string `json:"seed"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Seed == "" {
			in.Seed = r.PathValue("id")
		}
		if err := s.Sessions.snapshot(r.PathValue("id"), in.Seed, r.URL.Query().Get("replace") == "true"); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 201, map[string]string{"seed": in.Seed})
	})
	mux.HandleFunc("DELETE /__admin/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		id := r.PathValue("id")
		ss := s.Sessions
		ss.mu.Lock()
		defer ss.mu.Unlock()
		if id == ss.active {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "session " + id + " is active: switch to another first"})
			return
		}
		if _, err := os.Stat(ss.sessionDir(id)); !sessionName.MatchString(id) || err != nil {
			writeJSON(w, 404, map[string]string{"error": "no session " + id})
			return
		}
		if err := os.RemoveAll(ss.sessionDir(id)); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 200, map[string]string{"deleted": id})
	})
	mux.HandleFunc("DELETE /__admin/seeds/{name}", func(w http.ResponseWriter, r *http.Request) {
		if off(w) {
			return
		}
		name := r.PathValue("name")
		if _, err := os.Stat(s.Sessions.seedDir(name)); !sessionName.MatchString(name) || err != nil {
			writeJSON(w, 404, map[string]string{"error": "no seed " + name})
			return
		}
		os.RemoveAll(s.Sessions.seedDir(name))
		writeJSON(w, 200, map[string]string{"deleted": name})
	})
}

// sessionWrite: the admin calls that take the session lock themselves.
func sessionWrite(r *http.Request) bool {
	return r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/__admin/sessions")
}

// A run without -session gets its own session named AutoPrefix+time; only
// the newest KeepAuto of those stay on disk.
const (
	AutoPrefix = "auto-"
	KeepAuto   = 20
)

// PruneAuto deletes all but the newest keep auto sessions (never the active
// one) and says how many went. Names sort by time.
func (ss *Sessions) PruneAuto(keep int) int {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ents, _ := os.ReadDir(filepath.Join(ss.Dir, "sessions"))
	auto := []string{}
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), AutoPrefix) && sessionName.MatchString(e.Name()) && e.Name() != ss.active {
			auto = append(auto, e.Name())
		}
	}
	sort.Strings(auto)
	if strings.HasPrefix(ss.active, AutoPrefix) {
		keep-- // the active one is one of them
	}
	n := 0
	for len(auto) > keep {
		if os.RemoveAll(ss.sessionDir(auto[0])) == nil {
			n++
		}
		auto = auto[1:]
	}
	return n
}
