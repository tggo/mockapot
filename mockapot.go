// Package mockapot runs a mockapot server inside Go tests: the mocks dir
// (stubs in mappings/, resources.json, git repos) lives in testdata and is
// the test's cassette.
//
//	func TestCreateRepo(t *testing.T) {
//		m := mockapot.Start(t, "testdata/github", mockapot.Preset("github"),
//			mockapot.Record("https://api.github.com")) // only with MOCKAPOT_RECORD=1
//		client := github.NewClient(nil).WithEnterpriseURLs(m.URL+"/api/v3/", m.URL)
//		// ... the test ...
//		m.AssertCalled(t, "POST", "/api/v3/orgs/acme/repos")
//	}
//
// A plain go test only replays: no network, and a request nothing answered
// (a miss or an error) fails the test with its method and path. With
// MOCKAPOT_RECORD=1 an unknown request goes to the Record target and its
// answer is saved as a stub in the testdata dir, to commit with the test.
// Look at what was saved before committing: answers can carry tokens.
//
// Replay serves a copy of the dir, so a test never changes testdata;
// records, PRs and pushed repos start from what the dir holds and vanish
// with the test. No LLM, no latency, no chaos: answers are deterministic.
package mockapot

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/gitrepo"
	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/resource"
	"github.com/tggo/mockapot/internal/server"
	"github.com/tggo/mockapot/internal/stub"
)

// RecordEnv turns recording on: MOCKAPOT_RECORD=1 go test ./...
const RecordEnv = "MOCKAPOT_RECORD"

// Mock is a running server for one test.
type Mock struct {
	URL string // http://127.0.0.1:<port>, no trailing slash

	srv *server.Server
}

// Call is one request the server got.
type Call struct {
	Method, URI string // URI: path and query as sent
	Status      int
	Source      string // stub, state, git, spec, rec, miss, error
	Body        string // request body (cut at 64 KB)
}

type config struct {
	presets     []string
	record      string
	allowMisses bool
	redact      [][2]string // value, placeholder
	beforeSave  []func(*Recording)
	beforeLoad  []func(*Recording)
	// beforeResponse: replay only
	beforeResponse []func(*Recording)
}

// Option changes how Start sets the server up.
type Option func(*config)

// Preset adds a ready-made mock (github, intercom, ...) to the dir, as
// -preset does. It never overwrites files the dir has.
func Preset(names ...string) Option {
	return func(c *config) { c.presets = append(c.presets, names...) }
}

// Record names the real API to record from when MOCKAPOT_RECORD=1. Without
// that variable it does nothing.
func Record(baseURL string) Option { return func(c *config) { c.record = baseURL } }

// AllowMisses keeps a request nothing answered from failing the test (for
// a test that checks how the client handles a 404 from a miss).
func AllowMisses() Option { return func(c *config) { c.allowMisses = true } }

// Start serves dir for the test and stops at its end. dir is made if it
// does not exist.
func Start(t testing.TB, dir string, opts ...Option) *Mock {
	t.Helper()
	var c config
	for _, o := range opts {
		o(&c)
	}
	recording := c.record != "" && os.Getenv(RecordEnv) == "1"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range c.presets { // into testdata: the cassette holds what it plays
		if _, err := preset.Apply(p, dir, false); err != nil {
			t.Fatal(err)
		}
	}
	serveDir := dir // recording saves stubs into testdata itself
	if !recording {
		serveDir = filepath.Join(t.TempDir(), "mocks")
		if err := os.CopyFS(serveDir, os.DirFS(dir)); err != nil {
			t.Fatalf("mockapot: copy %s: %v", dir, err)
		}
		if err := loadHooks(serveDir, c.beforeLoad); err != nil {
			t.Fatal(err)
		}
	}
	stubs, err := stub.Open(serveDir)
	if err != nil {
		t.Fatal(err)
	}
	stubs.SetLatency(0)
	res, err := resource.Open(serveDir)
	if err != nil {
		t.Fatal(err)
	}
	res.UseState(t.TempDir()) // records start empty and are never written to testdata
	jr, _ := journal.New(10000, "")
	srv := &server.Server{Stubs: stubs, Res: res, Journal: jr}
	srv.Git = newGit(serveDir)
	if recording {
		if srv.Target, err = url.Parse(c.record); err != nil {
			t.Fatal(err)
		}
	}
	srv.BeforeSave = c.saveHook
	srv.Init(false, "")
	var h http.Handler = srv
	if !recording {
		h = replay(srv, c.redact, c.beforeResponse)
	}
	ts := httptest.NewServer(h)
	m := &Mock{URL: ts.URL, srv: srv}
	t.Cleanup(func() {
		ts.Close()
		if c.allowMisses {
			return
		}
		for _, call := range m.Calls() {
			if call.Source == "miss" || call.Source == "error" {
				t.Errorf("mockapot: nothing answered %s %s (%d, %s); add a stub to %s or record it with %s=1",
					call.Method, call.URI, call.Status, call.Source, dir, RecordEnv)
			}
		}
	})
	return m
}

// Calls lists the requests so far, oldest first.
func (m *Mock) Calls() []Call {
	all := m.srv.Journal.All()
	out := make([]Call, 0, len(all))
	for _, e := range all {
		out = append(out, Call{Method: e.Method, URI: e.URI, Status: e.Status, Source: e.Source, Body: e.ReqBody})
	}
	return out
}

// Called counts the requests with this method and path (query ignored).
func (m *Mock) Called(method, path string) int {
	n := 0
	for _, c := range m.Calls() {
		p, _, _ := strings.Cut(c.URI, "?")
		if c.Method == method && p == path {
			n++
		}
	}
	return n
}

// AssertCalled fails the test unless method path was called at least once.
func (m *Mock) AssertCalled(t testing.TB, method, path string) {
	t.Helper()
	if m.Called(method, path) == 0 {
		t.Errorf("mockapot: %s %s was not called; calls: %s", method, path, m.summary())
	}
}

// AssertNotCalled fails the test if method path was called.
func (m *Mock) AssertNotCalled(t testing.TB, method, path string) {
	t.Helper()
	if n := m.Called(method, path); n > 0 {
		t.Errorf("mockapot: %s %s was called %d times", method, path, n)
	}
}

func (m *Mock) summary() string {
	var b strings.Builder
	for _, c := range m.Calls() {
		b.WriteString("\n  " + c.Method + " " + c.URI)
	}
	if b.Len() == 0 {
		return "none"
	}
	return b.String()
}

// newGit keeps pushes in <dir>/git, the copy's when replaying: a repo the
// cassette holds can be cloned, one the test pushes is gone after it.
func newGit(dir string) *gitrepo.Handler {
	root, _ := filepath.Abs(filepath.Join(dir, "git"))
	return &gitrepo.Handler{Root: root}
}
