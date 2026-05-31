package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The journal names the preset that answered, so the dashboard can label the
// row; a hand-written stub gets no label.
func TestJournalNamesPreset(t *testing.T) {
	srv, _ := vendorServer(t, "intercom")
	r := httptest.NewRequest("GET", "/intercom/contacts/abc123", nil)
	r.Header.Set("Authorization", "Bearer tok")
	srv.ServeHTTP(httptest.NewRecorder(), r)
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nothing-here", nil))
	e := srv.Journal.List("", 2)
	if len(e) != 2 {
		t.Fatalf("journal: %d", len(e))
	}
	var hit, miss = e[1], e[0]
	if !strings.HasPrefix(hit.URI, "/intercom") {
		hit, miss = miss, hit
	}
	if hit.Preset != "intercom" || hit.Source != "stub" {
		t.Fatalf("hit: %+v", hit)
	}
	if miss.Preset != "" {
		t.Fatalf("miss labelled %q", miss.Preset)
	}
	if presetOf("github-repos", "-") != "github" || presetOf("githubber-x", "-") != "" || presetOf("my stub", " preset: ") != "" {
		t.Fatal("presetOf")
	}
}
