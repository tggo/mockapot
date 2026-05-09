// Package preset writes ready-made mocks for a known API into a mocks dir.
// Files are only added, never overwritten: once written they are the user's
// to edit, and a second start with the same preset changes nothing.
package preset

import (
	"embed"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"
)

//go:embed github
var files embed.FS

// Preset is one API: its embedded files and an optional OpenAPI spec to fetch.
type Preset struct {
	Name    string
	SpecURL string // downloaded into specs/ when missing ("" = none)
	Spec    string // file name under specs/
}

// The GHES spec is pinned to one commit of github/rest-api-description, so a
// run is reproducible; bump it deliberately.
var presets = map[string]Preset{
	"github": {
		Name:    "github",
		SpecURL: "https://raw.githubusercontent.com/github/rest-api-description/6d14f829a5/descriptions/ghes-3.23/ghes-3.23.json",
		Spec:    "ghes-3.23.json",
	},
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
		return nil
	})
	if err != nil {
		return wrote, err
	}
	if withSpec && p.SpecURL != "" {
		dst := filepath.Join(dir, "specs", p.Spec)
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			if err := download(p.SpecURL, dst); err != nil {
				return wrote, fmt.Errorf("spec: %w (start with -preset-spec=false to skip it)", err)
			}
			wrote = append(wrote, dst)
		}
	}
	return wrote, nil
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
