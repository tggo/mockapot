package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
)

func TestAdminRefusesCrossSite(t *testing.T) {
	s := setup(t)
	stubBody := `{"request":{"method":"GET","urlPath":"/x"},"response":{"body":"<script>steal()</script>"}}`
	cases := []struct {
		name   string
		header map[string]string
		want   int
	}{
		{"curl, no browser headers", nil, 201},
		{"dashboard, same origin", map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}, 201},
		{"evil page no-cors POST", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403},
		{"old browser, Origin only", map[string]string{"Origin": "https://evil.example"}, 403},
		{"sandboxed stub page", map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}, 403},
		{"other port on localhost", map[string]string{"Origin": "http://example.com:3000", "Sec-Fetch-Site": "same-site"}, 403},
	}
	for _, c := range cases {
		req := httptest.NewRequest("POST", "/__admin/mappings", strings.NewReader(stubBody))
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
	// Mocked responses are sandboxed, so stub HTML gets an opaque origin.
	if csp := do(s, "GET", "/x", "").Header().Get("Content-Security-Policy"); csp != "sandbox" {
		t.Errorf("mock response CSP: %q", csp)
	}
	// The dashboard itself must not be sandboxed.
	if csp := do(s, "GET", "/__ui/", "").Header().Get("Content-Security-Policy"); csp != "" {
		t.Errorf("dashboard CSP: %q", csp)
	}
}

func TestSecretsRedacted(t *testing.T) {
	s := setup(t)
	jsonl := t.TempDir() + "/requests.jsonl"
	j, err := journal.New(10, jsonl)
	must(t, err)
	s.Journal = j
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/me","headers":{"Authorization":{"equalTo":"Bearer real-token-123"}}},
	  "response":{"headers":{"Set-Cookie":"sid=cookie-456"},"body":"me"}}`)

	req := httptest.NewRequest("GET", "/me", nil)
	req.Header.Set("Authorization", "Bearer real-token-123")
	req.Header.Set("X-Api-Key", "key-789")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Body.String() != "me" {
		t.Fatalf("stub must still match the real header: %q", w.Body.String())
	}
	wrong := httptest.NewRequest("GET", "/me", nil)
	wrong.Header.Set("Authorization", "Bearer wrong-token-000")
	s.ServeHTTP(httptest.NewRecorder(), wrong)

	all := do(s, "GET", "/__admin/requests", "").Body.String()
	for _, secret := range []string{"real-token-123", "key-789", "cookie-456", "wrong-token-000"} {
		if strings.Contains(all, secret) {
			t.Errorf("%s leaked into /__admin/requests", secret)
		}
	}
	onDisk, _ := os.ReadFile(jsonl)
	if len(onDisk) == 0 || strings.Contains(string(onDisk), "real-token-123") || strings.Contains(string(onDisk), "cookie-456") {
		t.Errorf("requests.jsonl: empty or leaks a secret")
	}
	var list []journal.Entry
	must(t, json.Unmarshal([]byte(all), &list))
	ok := list[1]
	if got := ok.ReqHeaders["Authorization"][0]; got != "Bearer [redacted]" {
		t.Errorf("auth: %q", got)
	}
	if got := ok.RespHeaders["Set-Cookie"][0]; got != "[redacted]" {
		t.Errorf("set-cookie: %q", got)
	}
	if w.Header().Get("Set-Cookie") != "sid=cookie-456" {
		t.Errorf("the client must still get the real cookie")
	}

	s.LogSecrets = true
	s.ServeHTTP(httptest.NewRecorder(), req)
	if !strings.Contains(do(s, "GET", "/__admin/requests?limit=1", "").Body.String(), "real-token-123") {
		t.Errorf("-log-secrets must keep the value")
	}
}

func TestDashboardOpensFromOtherSite(t *testing.T) {
	s := setup(t)
	for _, p := range []string{"/__ui/", "/llm.md"} {
		req := httptest.NewRequest("GET", p, nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("%s from a link: %d", p, w.Code)
		}
	}
}
