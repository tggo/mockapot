package preset

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyUnknownPreset(t *testing.T) {
	_, err := Apply("nope", t.TempDir(), false)
	if err == nil || !strings.Contains(err.Error(), `unknown preset "nope"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	wrote, err := Apply("intercom", dir, false)
	if err != nil || len(wrote) == 0 {
		t.Fatalf("first apply: %v, wrote %d", err, len(wrote))
	}
	// the user edits one file; a second apply must keep it and write nothing
	edited := wrote[0]
	if err := os.WriteFile(edited, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	wrote2, err := Apply("intercom", dir, false)
	if err != nil || len(wrote2) != 0 {
		t.Fatalf("second apply: %v, wrote %v", err, wrote2)
	}
	if b, _ := os.ReadFile(edited); string(b) != "mine" {
		t.Fatalf("edited file was overwritten: %q", b)
	}
}

func TestApplyWritesPathVariantForVendorPreset(t *testing.T) {
	dir := t.TempDir()
	wrote, err := Apply("intercom", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	var variants int
	for _, w := range wrote {
		if !strings.HasSuffix(w, "-path.json") {
			continue
		}
		variants++
		var m struct {
			Request map[string]any `json:"request"`
		}
		b, _ := os.ReadFile(w)
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v", w, err)
		}
		if m.Request["host"] != nil {
			t.Errorf("%s still pinned to a host", w)
		}
	}
	if variants == 0 {
		t.Fatal("no -path.json variant written for a host-pinned vendor preset")
	}
}

func TestApplyGithubHasNoPathVariant(t *testing.T) {
	wrote, err := Apply("github", t.TempDir(), false)
	if err != nil || len(wrote) == 0 {
		t.Fatalf("%v, %d files", err, len(wrote))
	}
	for _, w := range wrote {
		if strings.HasSuffix(w, "-path.json") {
			t.Errorf("OwnPaths preset got a path variant: %s", w)
		}
	}
}

// withSpecServer points the intercom preset's spec at a local server.
func withSpecServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	old := presets["intercom"]
	p := old
	p.SpecURL = ts.URL + "/spec.yaml"
	presets["intercom"] = p
	t.Cleanup(func() { presets["intercom"] = old })
}

func TestApplyDownloadsSpecOnce(t *testing.T) {
	calls := 0
	withSpecServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte("openapi: 3.0.0\n"))
	})
	dir := t.TempDir()
	if _, err := Apply("intercom", dir, true); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(dir, "specs", "intercom-2.14.yaml")
	if b, _ := os.ReadFile(spec); string(b) != "openapi: 3.0.0\n" {
		t.Fatalf("spec content = %q", b)
	}
	if _, err := os.Stat(spec + ".part"); !os.IsNotExist(err) {
		t.Errorf(".part file left behind: %v", err)
	}
	if _, err := Apply("intercom", dir, true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("spec downloaded %d times, want 1 (existing file wins)", calls)
	}
}

func TestApplySpecDownloadFailure(t *testing.T) {
	withSpecServer(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	dir := t.TempDir()
	wrote, err := Apply("intercom", dir, true)
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "without -preset-spec") {
		t.Fatalf("err = %v", err)
	}
	if len(wrote) == 0 {
		t.Error("the stub files written before the failed download should still be reported")
	}
	if _, err := os.Stat(filepath.Join(dir, "specs", "intercom-2.14.yaml")); !os.IsNotExist(err) {
		t.Error("a failed download must not leave a spec file")
	}
}

func TestApplyNoSpecForVendorWithoutURL(t *testing.T) {
	dir := t.TempDir()
	if _, err := Apply("onesignal", dir, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "specs")); !os.IsNotExist(err) {
		t.Error("preset without a spec URL created specs/")
	}
}

func TestDownloadConnectionError(t *testing.T) {
	ts := httptest.NewServer(nil)
	url := ts.URL
	ts.Close()
	if err := download(url, filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("want an error for a closed server")
	}
}

func TestPathPrefixAndNames(t *testing.T) {
	if got := PathPrefix("intercom"); got != "/intercom" {
		t.Errorf("intercom prefix = %q", got)
	}
	if got := PathPrefix("github"); got != "" {
		t.Errorf("github prefix = %q, want empty (own paths)", got)
	}
	if got := PathPrefix("unknown"); got != "" {
		t.Errorf("unknown prefix = %q", got)
	}
	names := Names()
	if len(names) != len(presets) || names[0] > names[len(names)-1] {
		t.Errorf("Names() = %v", names)
	}
}

func TestPathVariant(t *testing.T) {
	cases := []struct {
		name, in string
		wantOK   bool
		wantURL  string
	}{
		{"url", `{"name":"n","request":{"host":"h","url":"/a"}}`, true, "/p/a"},
		{"urlPattern", `{"request":{"host":"h","urlPattern":"/a/.*"}}`, true, "/p/a/.*"},
		{"no host", `{"request":{"url":"/a"}}`, false, ""},
		{"no request", `{}`, false, ""},
		{"host but no path", `{"request":{"host":"h"}}`, false, ""},
		{"bad json", `{`, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ok := pathVariant([]byte(c.in), "p")
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v", ok, c.wantOK)
			}
			if !ok {
				return
			}
			var raw map[string]any
			if err := json.Unmarshal(out, &raw); err != nil {
				t.Fatal(err)
			}
			req := raw["request"].(map[string]any)
			if req["host"] != nil {
				t.Error("host not removed")
			}
			for _, k := range []string{"url", "urlPattern"} {
				if v, ok := req[k]; ok && v != c.wantURL {
					t.Errorf("%s = %v, want %s", k, v, c.wantURL)
				}
			}
			if n, _ := raw["name"].(string); n != "" && !strings.Contains(n, "base path /p") {
				t.Errorf("name = %q", n)
			}
		})
	}
}
