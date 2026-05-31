package mockapot_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot"
)

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func cassette(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "testdata")
	os.MkdirAll(filepath.Join(dir, "mappings"), 0o755)
	os.WriteFile(filepath.Join(dir, "mappings", "hello.json"),
		[]byte(`{"request":{"method":"GET","urlPath":"/hello"},"response":{"status":200,"body":"hi"}}`), 0o644)
	return dir
}

func TestReplay(t *testing.T) {
	dir := cassette(t)
	m := mockapot.Start(t, dir)
	if st, body := get(t, m.URL+"/hello?x=1"); st != 200 || body != "hi" {
		t.Fatalf("%d %q", st, body)
	}
	m.AssertCalled(t, "GET", "/hello")
	m.AssertNotCalled(t, "POST", "/hello")
	if m.Called("GET", "/hello") != 1 || m.Calls()[0].URI != "/hello?x=1" {
		t.Fatalf("calls: %+v", m.Calls())
	}
}

// a miss fails the test that made it
func TestMissFails(t *testing.T) {
	dir := cassette(t)
	ft := &fakeT{TB: t, dir: t.TempDir}
	m := mockapot.Start(ft, dir)
	get(t, m.URL+"/nope")
	ft.cleanup()
	if !strings.Contains(ft.errs, "nothing answered GET /nope") {
		t.Fatalf("errors: %q", ft.errs)
	}
	ft2 := &fakeT{TB: t, dir: t.TempDir}
	m2 := mockapot.Start(ft2, dir, mockapot.AllowMisses())
	get(t, m2.URL+"/nope")
	ft2.cleanup()
	if ft2.errs != "" {
		t.Fatalf("AllowMisses: %q", ft2.errs)
	}
}

// recording saves answers into the cassette; without the env var Record is off
func TestRecord(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "real "+r.URL.Path) }))
	defer up.Close()
	dir := cassette(t)

	t.Run("off", func(t *testing.T) {
		m := mockapot.Start(t, dir, mockapot.Record(up.URL), mockapot.AllowMisses())
		if st, _ := get(t, m.URL+"/users/1"); st != 404 {
			t.Fatalf("replay reached upstream: %d", st)
		}
	})
	t.Run("on", func(t *testing.T) {
		t.Setenv(mockapot.RecordEnv, "1")
		m := mockapot.Start(t, dir, mockapot.Record(up.URL))
		if _, body := get(t, m.URL+"/users/1"); body != "real /users/1" {
			t.Fatalf("record: %q", body)
		}
	})
	t.Run("replay", func(t *testing.T) {
		up.Close() // no network now
		m := mockapot.Start(t, dir)
		if st, body := get(t, m.URL+"/users/1"); st != 200 || body != "real /users/1" {
			t.Fatalf("replay of the recording: %d %q", st, body)
		}
	})
}

// the GitHub preset with state; records do not leak between tests or into testdata
func TestPresetState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gh")
	for i := 0; i < 2; i++ {
		m := mockapot.Start(t, dir, mockapot.Preset("github"))
		resp, err := http.Post(m.URL+"/api/v3/orgs/acme/repos", "application/json", strings.NewReader(`{"name":"x"}`))
		if err != nil || resp.StatusCode != 201 {
			t.Fatalf("run %d: create %v %v", i, resp.StatusCode, err)
		}
		if st, _ := get(t, m.URL+"/api/v3/repos/acme/x"); st != 200 {
			t.Fatalf("get %d", st)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "resources.state.json")); err == nil {
		t.Fatal("state written into testdata")
	}
}

// fakeT catches Errorf and runs cleanups on demand.
type fakeT struct {
	testing.TB
	errs     string
	cleanups []func()
	dir      func() string
}

func (f *fakeT) Helper() {}
func (f *fakeT) Errorf(format string, a ...any) {
	f.errs += strings.TrimSpace(sprintf(format, a...)) + "\n"
}
func (f *fakeT) Fatal(a ...any)                 { panic(a) }
func (f *fakeT) Fatalf(format string, a ...any) { panic(sprintf(format, a...)) }
func (f *fakeT) Cleanup(fn func())              { f.cleanups = append(f.cleanups, fn) }
func (f *fakeT) TempDir() string                { return f.dir() }
func (f *fakeT) cleanup() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }
