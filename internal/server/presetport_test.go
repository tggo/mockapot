package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/preset"
)

// -preset intercom:8081: the port answers on the vendor's own paths, like
// the main port does under /intercom, and never exposes the admin API.
func TestPresetPort(t *testing.T) {
	srv, _ := vendorServer(t, "intercom")
	port := srv.PresetPort(preset.PathPrefix("intercom"))

	r := httptest.NewRequest("GET", "/contacts/abc123", nil)
	r.Header.Set("Authorization", "Bearer tok")
	rr := httptest.NewRecorder()
	port.ServeHTTP(rr, r)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"abc123"`) {
		t.Fatalf("own path: %d %s", rr.Code, rr.Body.String())
	}
	if e := srv.Journal.List("", 1); len(e) != 1 || e[0].Preset != "intercom" || e[0].URI != "/intercom/contacts/abc123" {
		t.Fatalf("journal: %+v", e)
	}
	for _, p := range []string{"/__admin/status", "/__ui/", "/__health", "/llm.md"} {
		rr = httptest.NewRecorder()
		port.ServeHTTP(rr, httptest.NewRequest("GET", p, nil))
		if rr.Code != 404 || strings.Contains(rr.Body.String(), "uptime") {
			t.Fatalf("%s on a preset port: %d %s", p, rr.Code, rr.Body.String())
		}
	}
	if preset.PathPrefix("github") != "" || preset.PathPrefix("nope") != "" {
		t.Fatal("github answers on its own paths; unknown presets have no prefix")
	}
}
