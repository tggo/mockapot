package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/llm"
	"github.com/tggo/mockapot/internal/proxy"
	"github.com/tggo/mockapot/internal/stub"
)

// proxyServer runs mockapot in proxy mode with two stubs on the same path
// for different hosts, and returns a client that goes through it and trusts
// its CA, like a service started with HTTPS_PROXY and SSL_CERT_FILE.
func proxyServer(t *testing.T) (*Server, *http.Client, string) {
	t.Helper()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "mappings"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "stripe.json"), []byte(`{
	  "request": {"method": "GET", "host": "api.stripe.com", "urlPath": "/v1/charges"},
	  "response": {"status": 200, "body": "stripe charges"}}`), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "other.json"), []byte(`{
	  "request": {"method": "GET", "host": "api.example.com", "urlPath": "/v1/charges"},
	  "response": {"status": 200, "body": "example charges"}}`), 0o644))
	st, err := stub.Open(dir)
	must(t, err)
	ca, err := proxy.LoadOrCreate(filepath.Join(dir, "ca"))
	must(t, err)
	s := &Server{Stubs: st, CA: ca}
	s.Init(false, "")
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.PEM) {
		t.Fatal("CA PEM does not parse")
	}
	pu, _ := url.Parse(ts.URL)
	c := &http.Client{Transport: &http.Transport{
		Proxy:             http.ProxyURL(pu),
		TLSClientConfig:   &tls.Config{RootCAs: pool},
		ForceAttemptHTTP2: true, // offered; the tunnel answers with HTTP/1.1
	}}
	return s, c, dir
}

func pget(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestProxyHTTPSPicksStubByHost(t *testing.T) {
	s, c, _ := proxyServer(t)
	if code, body := pget(t, c, "https://api.stripe.com/v1/charges"); code != 200 || body != "stripe charges" {
		t.Fatalf("stripe: %d %q", code, body)
	}
	if code, body := pget(t, c, "https://api.example.com/v1/charges"); code != 200 || body != "example charges" {
		t.Fatalf("example: %d %q", code, body)
	}
	e := s.Journal.List("", 2)
	if len(e) != 2 || e[1].Host != "api.stripe.com" || e[1].Source != "stub" || e[1].Mapping != "stripe.json" {
		t.Fatalf("journal: %+v", e)
	}
}

func TestProxyPlainHTTPAndMissHint(t *testing.T) {
	_, c, _ := proxyServer(t)
	if code, body := pget(t, c, "http://api.stripe.com/v1/charges"); code != 200 || body != "stripe charges" {
		t.Fatalf("plain http: %d %q", code, body)
	}
	code, body := pget(t, c, "https://api.github.com/v1/charges")
	if code != 404 || !strings.Contains(body, "host: want api.stripe.com, got api.github.com") {
		t.Fatalf("other host: %d %s", code, body)
	}
}

// Through the proxy, /__admin/ belongs to the real host, not to us.
func TestProxyNeverReachesAdmin(t *testing.T) {
	_, c, _ := proxyServer(t)
	if code, body := pget(t, c, "https://api.stripe.com/__admin/status"); code != 404 || strings.Contains(body, "uptime") {
		t.Fatalf("admin through proxy: %d %s", code, body)
	}
}

func TestProxyUntrustedClientFails(t *testing.T) {
	_, c, _ := proxyServer(t)
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{} // system roots only
	if _, err := c.Get("https://api.stripe.com/v1/charges"); err == nil {
		t.Fatal("a client that does not trust the CA must fail")
	}
}

func TestCAKeptAndIgnored(t *testing.T) {
	_, _, dir := proxyServer(t)
	ca := filepath.Join(dir, "ca")
	fi, err := os.Stat(filepath.Join(ca, "ca-key.pem"))
	must(t, err)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(filepath.Join(ca, ".gitignore")); string(b) != "*\n" {
		t.Fatalf(".gitignore %q", b)
	}
	a, _ := os.ReadFile(filepath.Join(ca, "ca.pem"))
	again, err := proxy.LoadOrCreate(ca)
	must(t, err)
	if string(again.PEM) != string(a) {
		t.Fatal("second start made a new CA")
	}
}

func TestCAEndpoint(t *testing.T) {
	s, _, _ := proxyServer(t)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("GET", "/__admin/ca.pem", nil))
	if rr.Code != 200 || !strings.HasPrefix(rr.Body.String(), "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	off := setup(t)
	rr = httptest.NewRecorder()
	off.ServeHTTP(rr, httptest.NewRequest("GET", "/__admin/ca.pem", nil))
	if rr.Code != 404 {
		t.Fatalf("proxy off: %d", rr.Code)
	}
}

// -record proxy: an unknown request goes to the host it was sent to and is
// saved as a stub pinned to that host.
func TestProxyRecordsFromRequestedHost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "real "+r.URL.Path)
	}))
	defer up.Close()
	s, c, dir := proxyServer(t)
	s.RecordProxied = true
	host := strings.TrimPrefix(up.URL, "http://")
	if code, body := pget(t, c, "http://"+host+"/v2/thing"); code != 200 || body != "real /v2/thing" {
		t.Fatalf("record: %d %q", code, body)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "mappings", "rec-*.json"))
	if len(files) != 1 {
		t.Fatalf("saved %v", files)
	}
	b, _ := os.ReadFile(files[0])
	if !strings.Contains(string(b), `"host": "127.0.0.1"`) {
		t.Fatalf("stub not pinned to host: %s", b)
	}
}

// -proxy -llm: an invented answer is pinned to its host, so the same path
// on another API asks the LLM again instead of getting a foreign stub.
func TestProxyLLMStubPinnedToHost(t *testing.T) {
	f := &statefulLLM{}
	s, c, _ := proxyServer(t)
	cl, err := llm.FromEnv(func(k string) string {
		return map[string]string{"LLM_BASE_URL": f.server(t).URL, "LLM_API_KEY": "k", "LLM_MODEL": "m"}[k]
	}, "")
	must(t, err)
	s.LLM = cl
	s.Init(true, "")
	pget(t, c, "https://api.stripe.com/v1/users")
	pget(t, c, "https://api.github.com/v1/users")
	if len(f.prompts) != 2 {
		t.Fatalf("LLM calls: %d, want one per host", len(f.prompts))
	}
	pget(t, c, "https://api.stripe.com/v1/users")
	if len(f.prompts) != 2 {
		t.Fatalf("second stripe call must hit its saved stub: %d LLM calls", len(f.prompts))
	}
	files, _ := filepath.Glob(filepath.Join(s.Stubs.Dir(), "mappings", "llm-*.json"))
	hosts := map[string]bool{}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, h := range []string{"api.stripe.com", "api.github.com"} {
			if strings.Contains(string(b), `"host": "`+h+`"`) {
				hosts[h] = true
			}
		}
	}
	if len(files) != 2 || len(hosts) != 2 {
		t.Fatalf("want 2 host-pinned llm stubs, got %v %v", files, hosts)
	}
}

func TestProxyResponsesNotSandboxed(t *testing.T) {
	_, c, _ := proxyServer(t)
	resp, err := c.Get("https://api.stripe.com/v1/charges")
	must(t, err)
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "" {
		t.Fatalf("proxied response sandboxed: %q", csp)
	}
	direct := setup(t)
	if rr := do(direct, "GET", "/users/1", ""); rr.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("a direct response must stay sandboxed")
	}
}

func TestModeShowsRecordProxy(t *testing.T) {
	s, _, _ := proxyServer(t)
	s.RecordProxied = true
	rr := do(s, "GET", "/__admin/status", "")
	if !strings.Contains(rr.Body.String(), `"mode": "record → each request's real host (proxy) · proxy mode (HTTPS_PROXY)"`) || !strings.Contains(rr.Body.String(), `"proxy": true`) {
		t.Fatalf("%s", rr.Body.String())
	}
	if md := do(s, "GET", "/llm.md", "").Body.String(); !strings.Contains(md, "**record") {
		t.Fatalf("llm.md mode: %.400s", md)
	}
}
