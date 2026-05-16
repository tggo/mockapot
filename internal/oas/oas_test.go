package oas

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const vendorSpec = `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /repo:
    get:
      responses:
        "200":
          description: ok
          content:
            "application/vnd.github+json; charset=utf-8":
              schema: {type: object}
              examples:
                zeta: {value: {name: "zeta"}}
                alpha: {value: {name: "alpha"}}
                mid: {value: {name: "mid"}}
            "text/plain":
              schema: {type: string}
`

func TestVendorJSONAndStableExample(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v.yaml")
	if err := os.WriteFile(p, []byte(vendorSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ { // map order changes between iterations
		m, ok := s.Find(httptest.NewRequest("GET", "/repo", nil))
		if !ok {
			t.Fatal("no route")
		}
		if m.MediaType != "application/vnd.github+json" {
			t.Fatalf("media type %q", m.MediaType)
		}
		if got := m.Example.(map[string]any)["name"]; got != "alpha" {
			t.Fatalf("run %d picked example %v, want alpha (first by name)", i, got)
		}
	}
}
