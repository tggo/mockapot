package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/resource"
	"github.com/tggo/mockapot/internal/stub"
)

// sessionServer is a GitHub-preset server on mocks dir dir in session id,
// as main starts it; a second call with the same dir is a restart.
func sessionServer(t *testing.T, dir, id, seed string) *Server {
	t.Helper()
	preset.Apply("github", dir, false) // never overwrites: a restart keeps the files
	stubs, err := stub.Open(dir)
	must(t, err)
	res, err := resource.Open(dir)
	must(t, err)
	jr, _ := journal.New(100, "")
	s := &Server{Stubs: stubs, Res: res, Journal: jr}
	s.Init(false, "")
	s.Sessions = &Sessions{Dir: dir}
	_, err = s.OpenSession(id, seed)
	must(t, err)
	return s
}

// MOCKAPOT-48: a restart with the same session keeps records and git; seeds
// give independent sessions; every change is in events.jsonl.
func TestSessionRestartAndSeeds(t *testing.T) {
	dir := t.TempDir()
	s := sessionServer(t, dir, "sb", "")
	ghCall(t, s, "POST", "/api/v3/orgs/acme/repos", `{"name":"infra"}`, 201)
	seedRepo(t, s.Git.Root, "acme", "infra") // as a git push into the session's store
	ghCall(t, s, "POST", "/api/v3/repos/acme/infra/pulls", `{"head":"feature/x","base":"main","title":"t"}`, 201)
	pr := obj(ghCall(t, s, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200))

	// restart: a new process on the same dir and session
	s2 := sessionServer(t, dir, "sb", "")
	if got := obj(ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200)); got["id"] != pr["id"] || obj(got["head"])["sha"] != obj(pr["head"])["sha"] {
		t.Fatalf("after restart: %v, was %v", got, pr)
	}
	if b := list(ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/branches", "", 200)); len(b) != 2 {
		t.Fatalf("git after restart: %d branches", len(b))
	}
	ev, _ := os.ReadFile(filepath.Join(dir, "sessions", "sb", "events.jsonl"))
	if lines := strings.Split(strings.TrimSpace(string(ev)), "\n"); len(lines) != 2 || !strings.Contains(lines[1], `"/api/v3/repos/acme/infra/pulls"`) {
		t.Fatalf("events: %s", ev)
	}

	// seed from it; two sessions from the seed do not see each other
	ghCall(t, s2, "POST", "/__admin/sessions/sb/snapshot", `{"seed":"base"}`, 201)
	ghCall(t, s2, "POST", "/__admin/sessions/sb/snapshot", `{"seed":"base"}`, 409)
	ghCall(t, s2, "POST", "/__admin/sessions", `{"session_id":"a","seed":"base"}`, 201)
	ghCall(t, s2, "POST", "/api/v3/repos/acme/infra/pulls", `{"head":"feature/x","base":"main","title":"in a"}`, 201)
	ghCall(t, s2, "POST", "/__admin/sessions", `{"session_id":"b","seed":"base"}`, 201)
	ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200) // from the seed
	ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/2", "", 404) // a's PR is not here
	if b := list(ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/branches", "", 200)); len(b) != 2 {
		t.Fatalf("git from the seed: %d branches", len(b))
	}
	ghCall(t, s2, "POST", "/__admin/sessions", `{"session_id":"b"}`, 409)
	ghCall(t, s2, "POST", "/__admin/sessions/a/switch", ``, 200)
	ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/2", "", 200)

	// reset: back to the seed
	ghCall(t, s2, "POST", "/__admin/sessions/reset", ``, 200)
	ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/2", "", 404)
	ghCall(t, s2, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200)

	ghCall(t, s2, "DELETE", "/__admin/sessions/a", ``, 409) // active
	ghCall(t, s2, "DELETE", "/__admin/sessions/b", ``, 200)
	l := obj(ghCall(t, s2, "GET", "/__admin/sessions", ``, 200))
	if l["active"] != "a" || l["seed"] != "base" || len(list(l["sessions"])) != 2 || len(list(l["seeds"])) != 1 {
		t.Fatalf("list: %v", l)
	}
	ghCall(t, s2, "POST", "/__admin/sessions", `{"session_id":"../x"}`, 400)
	ghCall(t, s2, "POST", "/__admin/sessions", `{"session_id":"c","seed":"nope"}`, 400)

	// -seed on start: a new session from it; an existing one keeps its state
	s3 := sessionServer(t, dir, "fresh", "base")
	ghCall(t, s3, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200)
	s4 := sessionServer(t, dir, "sb", "nope") // exists: seed ignored, no error
	ghCall(t, s4, "GET", "/api/v3/repos/acme/infra/pulls/1", "", 200)
}

func TestSessionsOff(t *testing.T) {
	s := githubServer(t)
	ghCall(t, s, "GET", "/__admin/sessions", "", 200)
	ghCall(t, s, "POST", "/__admin/sessions", `{"session_id":"a"}`, 409)
}

func TestPruneAuto(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"auto-1", "auto-2", "auto-3", "auto-4", "keepme"} {
		must(t, os.MkdirAll(filepath.Join(dir, "sessions", id), 0o755))
	}
	ss := &Sessions{Dir: dir, active: "auto-4"}
	if n := ss.PruneAuto(2); n != 2 {
		t.Fatalf("removed %d", n)
	}
	ents, _ := os.ReadDir(filepath.Join(dir, "sessions"))
	got := ""
	for _, e := range ents {
		got += e.Name() + " "
	}
	if got != "auto-3 auto-4 keepme " {
		t.Fatalf("left %q", got)
	}
}

// MOCKAPOT-48: the dashboard keeps GET /__admin/events open for hours. It must
// not hold the session lock: a reset or switch would wait for it forever and
// every new request would queue behind the waiting writer.
func TestSessionSwitchWithOpenEventStream(t *testing.T) {
	dir := t.TempDir()
	s := sessionServer(t, dir, "one", "")
	srv := httptest.NewServer(s)
	defer srv.Close()
	defer close(s.stop) // ends the stream so srv.Close does not wait for it

	stream, err := http.Get(srv.URL + "/__admin/events")
	must(t, err)
	defer stream.Body.Close()
	buf := make([]byte, 8)
	if _, err := stream.Body.Read(buf); err != nil { // ": hello": the stream is open
		t.Fatal(err)
	}

	c := &http.Client{Timeout: 3 * time.Second}
	post := func(path, body string) {
		t.Helper()
		resp, err := c.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s with the event stream open: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("POST %s: %d", path, resp.StatusCode)
		}
	}
	post("/__admin/sessions", `{"session_id":"two"}`)
	post("/__admin/sessions/one/switch", ``)
	post("/__admin/sessions/reset", ``)
	for _, path := range []string{"/__health", "/__admin/sessions"} {
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
	}
}

// MOCKAPOT-48: list() runs under the read lock ServeHTTP took; taking it again
// deadlocks as soon as a writer is waiting between the two.
func TestSessionListTakesNoLock(t *testing.T) {
	ss := &Sessions{Dir: t.TempDir()}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	done := make(chan struct{})
	go func() { ss.list(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("list() waits for the session lock")
	}
}

// MOCKAPOT-48: "s1.new" and "s1.old" are valid ids. Building a session must
// not touch them, and a crashed half-copy must not show up as a session.
func TestSessionTempNamesAreNotIds(t *testing.T) {
	dir := t.TempDir()
	s := sessionServer(t, dir, "base", "")
	ghCall(t, s, "POST", "/__admin/sessions", `{"session_id":"s1.new"}`, 201)
	ghCall(t, s, "POST", "/__admin/sessions", `{"session_id":"s1.old"}`, 201)
	ghCall(t, s, "POST", "/__admin/sessions", `{"session_id":"s1"}`, 201)
	ghCall(t, s, "POST", "/__admin/sessions/reset", ``, 200)
	ghCall(t, s, "POST", "/__admin/sessions/s1/snapshot", `{"seed":"x.new"}`, 201)
	ghCall(t, s, "POST", "/__admin/sessions/s1/snapshot", `{"seed":"x"}`, 201)
	for _, id := range []string{"s1.new", "s1.old", "s1"} {
		if _, err := os.Stat(filepath.Join(dir, "sessions", id, "session.json")); err != nil {
			t.Fatalf("session %s lost: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "seeds", "x.new", "state")); err != nil {
		t.Fatalf("seed x.new lost: %v", err)
	}
	// a leftover of a crash
	must(t, os.MkdirAll(filepath.Join(dir, "sessions", ".tmp-auto-0-new", "state"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "sessions", ".tmp-auto-9-old"), 0o755))
	for _, e := range list(obj(ghCall(t, s, "GET", "/__admin/sessions", "", 200))["sessions"]) {
		if strings.HasPrefix(obj(e)["id"].(string), ".") {
			t.Fatalf("temp dir listed as a session: %v", e)
		}
	}
	s.Sessions.PruneAuto(0)
	if _, err := os.Stat(filepath.Join(dir, "sessions", ".tmp-auto-0-new")); err != nil {
		t.Fatalf("PruneAuto touched a temp dir: %v", err)
	}
	ghCall(t, s, "POST", "/__admin/sessions/..%2Fx/snapshot", `{"seed":"y"}`, 400)
	ghCall(t, s, "POST", "/__admin/sessions/.tmp-auto-0-new/snapshot", `{"seed":"y"}`, 400)
}
