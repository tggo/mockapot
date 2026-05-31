// Package preset writes ready-made mocks for a known API into a mocks dir.
// Files are only added, never overwritten: once written they are the user's
// to edit, and a second start with the same preset changes nothing.
package preset

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed github amplitude appsflyer esputnik google-analytics-admin intercom onesignal
var files embed.FS

// Preset is one API: its embedded files and an optional OpenAPI spec to fetch.
type Preset struct {
	Name    string
	SpecURL string // downloaded into specs/ when missing ("" = none)
	Spec    string // file name under specs/
	// OwnPaths: the stubs carry no host, so there is no /<preset>/ copy and
	// the preset answers on the API's own paths (GitHub: /api/v3, /repos...).
	OwnPaths bool
}

// The GHES spec is pinned to one commit of github/rest-api-description, so a
// run is reproducible; bump it deliberately.
var presets = map[string]Preset{
	"github": {
		Name:     "github",
		SpecURL:  "https://raw.githubusercontent.com/github/rest-api-description/6d14f829a5/descriptions/ghes-3.23/ghes-3.23.json",
		Spec:     "ghes-3.23.json",
		OwnPaths: true,
	},
	// The vendor presets are hand-written stubs from public docs; see
	// docs/vendor-presets.md. Only Intercom has a public spec with a
	// license that allows it (MIT), pinned to one commit of
	// intercom/Intercom-OpenAPI. The others have no spec here.
	"amplitude":              {Name: "amplitude"},
	"appsflyer":              {Name: "appsflyer"},
	"esputnik":               {Name: "esputnik"},
	"google-analytics-admin": {Name: "google-analytics-admin"},
	"intercom": {
		Name:    "intercom",
		SpecURL: "https://raw.githubusercontent.com/intercom/Intercom-OpenAPI/43011e3953a4478d6ffe5911f8867c94cd509b9d/descriptions/2.14/api.intercom.io.yaml",
		Spec:    "intercom-2.14.yaml",
	},
	"onesignal": {Name: "onesignal"},
}

// Names lists the presets.
func Names() []string {
	out := make([]string, 0, len(presets))
	for n := range presets {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// PathPrefix is where the preset answers when the base URL points at
// mockapot: "/intercom" for a vendor preset, "" for one on its own paths.
func PathPrefix(name string) string {
	if p, ok := presets[name]; ok && !p.OwnPaths {
		return "/" + name
	}
	return ""
}

// Apply writes the preset's files into dir (skipping existing ones) and,
// with withSpec, downloads its spec when it is not there yet. It returns the
// paths it wrote.
func Apply(name, dir string, withSpec bool) ([]string, error) {
	p, ok := presets[name]
	if !ok {
		return nil, fmt.Errorf("unknown preset %q (have %v)", name, Names())
	}
	var wrote []string
	err := fs.WalkDir(files, p.Name, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(p.Name, path)
		dst := filepath.Join(dir, rel)
		if _, err := os.Stat(dst); err == nil {
			return nil // the user's copy wins
		}
		b, err := files.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			return err
		}
		wrote = append(wrote, dst)
		// A stub pinned to the vendor's host serves proxy mode; its twin
		// under /<preset>/... serves a service whose base URL points here.
		if v, ok := pathVariant(b, p.Name); ok && strings.HasPrefix(rel, "mappings"+string(filepath.Separator)) {
			vdst := strings.TrimSuffix(dst, ".json") + "-path.json"
			if _, err := os.Stat(vdst); err == nil {
				return nil
			}
			if err := os.WriteFile(vdst, v, 0o644); err != nil {
				return err
			}
			wrote = append(wrote, vdst)
		}
		return nil
	})
	if err != nil {
		return wrote, err
	}
	if withSpec && p.SpecURL != "" {
		dst := filepath.Join(dir, "specs", p.Spec)
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			if err := download(p.SpecURL, dst); err != nil {
				return wrote, fmt.Errorf("spec: %w (start without -preset-spec to skip it)", err)
			}
			wrote = append(wrote, dst)
		}
	}
	return wrote, nil
}

// pathVariant turns a host-pinned mapping into one that matches any host
// under /<prefix>: "host": "api.intercom.io" + "/contacts/search" becomes
// "/intercom/contacts/search". Mappings without a host have no variant.
func pathVariant(raw []byte, prefix string) ([]byte, bool) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	req, _ := m["request"].(map[string]any)
	if req == nil || req["host"] == nil {
		return nil, false
	}
	delete(req, "host")
	moved := false
	for _, k := range []string{"url", "urlPath", "urlPattern", "urlPathPattern"} {
		if v, ok := req[k].(string); ok && strings.HasPrefix(v, "/") {
			req[k] = "/" + prefix + v
			moved = true
		}
	}
	if !moved {
		return nil, false
	}
	if n, ok := m["name"].(string); ok {
		m["name"] = n + " (base path /" + prefix + ")"
	}
	out, err := json.MarshalIndent(m, "", "  ")
	return append(out, '\n'), err == nil
}

func download(url, dst string) error {
	start := time.Now()
	c := &http.Client{Timeout: 2 * time.Minute}
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	log.Printf("preset: downloaded %s (%.1f MB, %s)", filepath.Base(dst), float64(n)/1e6, time.Since(start).Round(time.Millisecond))
	return os.Rename(tmp, dst)
}
