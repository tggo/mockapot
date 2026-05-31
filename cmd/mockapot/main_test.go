package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tggo/mockapot/internal/server"
	"github.com/tggo/mockapot/internal/stub"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// isolate keeps a developer's env and ./.env from changing a run.
func isolate(t *testing.T) {
	t.Helper()
	for _, k := range []string{"LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL", "CERBER_URL", "CERBER_API_KEY", "ANTHROPIC_API_KEY", "MOCKAPOT_ADMIN_TOKEN"} {
		t.Setenv(k, "")
	}
	t.Chdir(t.TempDir())
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestRunRejectsBadFlags(t *testing.T) {
	isolate(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"serve with llm", []string{"-serve", "-llm"}, "-serve: no -llm"},
		{"serve with record", []string{"-serve", "-record", "https://api.github.com"}, "-serve: no -record"},
		{"serve with har", []string{"-serve", "-import-har", "x.har"}, "-serve: no -import-har"},
		{"seed without session in serve", []string{"-serve", "-seed", "base"}, "-seed needs -session"},
		{"unknown preset", []string{"-preset", "nosuch"}, `unknown preset "nosuch"`},
		{"unknown preset with port", []string{"-preset", "nosuch:9001"}, `unknown preset "nosuch"`},
		{"journal sample above 1", []string{"-journal-sample", "1.5"}, "-journal-sample must be between 0 and 1"},
		{"journal sample below 0", []string{"-journal-sample", "-0.1"}, "-journal-sample must be between 0 and 1"},
		{"llm without credentials", []string{"-llm"}, "-llm needs"},
		{"bad latency", []string{"-latency", "fast"}, `latency "fast"`},
		{"bad chaos", []string{"-chaos", "maybe"}, `chaos "maybe"`},
		{"record proxy without proxy", []string{"-record", "proxy"}, "-record proxy needs -proxy"},
		{"record with bad url", []string{"-record", "http://[::1"}, "missing ']'"},
		{"missing har file", []string{"-import-har", "nope.har"}, "nope.har"},
		{"preset on the main address", []string{"-addr", "127.0.0.1:9", "-preset", "intercom:9"}, "-preset intercom: address 127.0.0.1:9 is already used"},
		{"same preset port twice", []string{"-preset", "intercom:9001,intercom:9001"}, "address 127.0.0.1:9001 is already used"},
		{"max-body not a number", []string{"-max-body", "big"}, "invalid value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			var stderr bytes.Buffer
			err := run(context.Background(), append([]string{"-dir", dir}, c.args...), &stderr)
			if err == nil {
				t.Fatalf("run(%v) = nil, want an error containing %q", c.args, c.want)
			}
			if got := err.Error() + stderr.String(); !strings.Contains(got, c.want) {
				t.Errorf("error %q (stderr %q) does not contain %q", err, stderr.String(), c.want)
			}
		})
	}
}

func TestRunFlagErrors(t *testing.T) {
	var stderr bytes.Buffer
	err := run(context.Background(), []string{"-no-such-flag"}, &stderr)
	var fe flagError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want a flagError (main exits 2 for it)", err)
	}
	if !strings.Contains(stderr.String(), "flag provided but not defined") || !strings.Contains(stderr.String(), "-serve") {
		t.Errorf("stderr should carry the message and the usage: %q", stderr.String())
	}

	stderr.Reset()
	if err := run(context.Background(), []string{"-h"}, &stderr); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: err = %v, want flag.ErrHelp", err)
	}
}

func TestRunBrokenMocksDir(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "specs"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "specs", "bad.yaml"), []byte("openapi: [unclosed"), 0o644)
	err := run(context.Background(), []string{"-dir", dir}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "bad.yaml") {
		t.Fatalf("err = %v, want one naming the broken spec", err)
	}
}

func TestRunStartsServesAndShutsDown(t *testing.T) {
	isolate(t)
	addr, presetAddr := freeAddr(t), freeAddr(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-dir", dir, "-addr", addr, "-preset", "intercom:" + presetAddr, "-session", "t1", "-shutdown-timeout", "5s"}, io.Discard)
	}()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(url string) (int, error) {
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer tok") // vendor stubs want a token
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if code, err := get("http://" + addr + "/__ready"); err == nil && code == 200 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run returned early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// the preset also answers on its own port, with the vendor's own paths;
	// the admin API is not reachable there
	if code, err := get("http://" + presetAddr + "/contacts/abc123"); err != nil || code != 200 {
		t.Errorf("preset port: %d, %v", code, err)
	}
	if code, _ := get("http://" + presetAddr + "/__ready"); code != 404 {
		t.Errorf("admin path on the preset port: %d, want 404", code)
	}
	// the preset files and the session landed in -dir
	for _, p := range []string{"mappings", filepath.Join("sessions", "t1")} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown returned %v, want a clean nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	if _, err := get("http://" + addr + "/__ready"); err == nil {
		t.Error("the listener is still up after shutdown")
	}
}

func TestRunServeModeStaysInMemory(t *testing.T) {
	isolate(t)
	addr := freeAddr(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"-serve", "-dir", dir, "-addr", addr, "-shutdown-timeout", "5s"}, io.Discard)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/__ready")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"requests.jsonl", "sessions"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("-serve must not create %s (err %v)", p, err)
		}
	}
}

func TestRunAddressInUse(t *testing.T) {
	isolate(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	err = run(context.Background(), []string{"-dir", t.TempDir(), "-addr", l.Addr().String()}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("err = %v, want address already in use", err)
	}
}

func TestListenShutdownTimeoutReportsCutRequests(t *testing.T) {
	stubs, err := stub.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &server.Server{Stubs: stubs}
	srv.Init(false, "")
	addr, extra := freeAddr(t), freeAddr(t)
	// a handler on the extra port that outlives the shutdown timeout
	release := make(chan struct{})
	started := make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- listen(ctx, srv, addr, map[string]http.Handler{extra: slow}, 0, 50*time.Millisecond)
	}()
	defer close(release)
	// wait until the extra port accepts, then leave one request in flight
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", extra)
		if err == nil {
			c.Close()
			break
		}
		if i > 200 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	go http.Get("http://" + extra + "/")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached the handler")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cut") {
			t.Fatalf("err = %v, want the cut-requests error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listen did not return")
	}
}

func TestHostOfPortOf(t *testing.T) {
	cases := []struct{ addr, host, port string }{
		{"127.0.0.1:8080", "127.0.0.1", ":8080"},
		{":8080", "", ":8080"},
		{"0.0.0.0:80", "0.0.0.0", ":80"},
		{"localhost", "", "localhost"},
		{"[::1]:9", "[::1]", ":9"},
		{"", "", ""},
	}
	for _, c := range cases {
		if got := hostOf(c.addr); got != c.host {
			t.Errorf("hostOf(%q) = %q, want %q", c.addr, got, c.host)
		}
		if got := portOf(c.addr); got != c.port {
			t.Errorf("portOf(%q) = %q, want %q", c.addr, got, c.port)
		}
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	body := "# comment\nMOCKAPOT_T_NEW=\"quoted\"\nMOCKAPOT_T_SET=from-file\n  MOCKAPOT_T_SPACE = x\nnot a pair\n#MOCKAPOT_T_COMMENTED=1\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOCKAPOT_T_SET", "from-env")
	t.Setenv("MOCKAPOT_T_NEW", "")
	t.Setenv("MOCKAPOT_T_COMMENTED", "")
	os.Unsetenv("MOCKAPOT_T_NEW")
	os.Unsetenv("MOCKAPOT_T_COMMENTED")
	loadDotEnv(p)
	if got := os.Getenv("MOCKAPOT_T_NEW"); got != "quoted" {
		t.Errorf("NEW = %q, want quotes stripped", got)
	}
	if got := os.Getenv("MOCKAPOT_T_SET"); got != "from-env" {
		t.Errorf("SET = %q, the real env must win", got)
	}
	if got := os.Getenv("MOCKAPOT_T_COMMENTED"); got != "" {
		t.Errorf("a commented line was loaded: %q", got)
	}
	loadDotEnv(filepath.Join(dir, "missing")) // no file: no panic, no effect
}

func TestVersionFlag(t *testing.T) {
	var out strings.Builder
	if err := run(context.Background(), []string{"-version"}, &out); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("err %v", err)
	}
	if !strings.HasPrefix(out.String(), "mockapot ") {
		t.Fatalf("out %q", out.String())
	}
}
