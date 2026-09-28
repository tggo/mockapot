// mockapot — a local mock server: WireMock stubs + OpenAPI specs + LLM fallback.
//
//	mockapot -dir mocks                                 # stubs + every spec in mocks/specs
//	mockapot -dir mocks -llm                            # + Haiku invents what is missing
//	mockapot -dir mocks -record https://api.github.com  # proxy the real API, save stubs
package main

import (
	"bufio"
	"context"
	"flag"
	"github.com/tggo/mockapot/internal/gitrepo"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/proxy"
	"github.com/tggo/mockapot/internal/resource"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/llm"
	"github.com/tggo/mockapot/internal/oas"
	"github.com/tggo/mockapot/internal/server"
	"github.com/tggo/mockapot/internal/stub"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address (admin API has no auth: keep it on localhost unless a container needs 0.0.0.0)")
	dir := flag.String("dir", "mocks", "mocks dir: mappings/, __files/, specs/")
	useLLM := flag.Bool("llm", false, "invent unknown responses with the LLM (needs LLM_BASE_URL+LLM_API_KEY, CERBER_URL+CERBER_API_KEY or ANTHROPIC_API_KEY)")
	model := flag.String("model", "", "LLM model (default: LLM_MODEL for OpenAI-compatible, claude-haiku-5-5 for Anthropic/cerber)")
	hint := flag.String("llm-hint", "", "what API this mock stands for, e.g. 'Google Calendar API v3'")
	latency := flag.String("latency", "real", "stub delays: off (dev, unit tests), real (as written) or x<N> (every delay N times longer, e.g. x3)")
	chaos := flag.String("chaos", "off", "stub chaos rules (failures at a rate): off, on, or x<N> (every rate N times higher)")
	chaosSeed := flag.Uint64("chaos-seed", 0, "seed for chaos, for a reproducible failure sequence (0 = random)")
	record := flag.String("record", "", "record mode: proxy unknown requests to this base URL and save stubs; with -proxy, \"proxy\" records each request from the host it was sent to")
	importHAR := flag.String("import-har", "", "save one stub per call in this HAR file (Chrome DevTools, mitmproxy, Charles) before serving")
	harHost := flag.Bool("har-host", false, "with -import-har: pin each stub to the host it was recorded from (for -proxy)")
	proxyMode := flag.Bool("proxy", false, "also act as an HTTP(S) proxy: clients set HTTPS_PROXY=http://<addr> and trust <dir>/ca/ca.pem (made on first use)")
	gitStore := flag.Bool("git-store", false, "keep git pushes in bare repos under <dir>/git (needs git); default: accept and discard")
	presetName := flag.String("preset", "", "add ready-made mocks for APIs into -dir (never overwrites), comma-separated; name:port also serves that preset on its own port with the API's own paths (intercom:8081). Presets: "+strings.Join(preset.Names(), ", "))
	publicHost := flag.String("public-host", "", "host[:port] that {{host}} in resources.json gives (clone_url, html_url), instead of the Host header the client called")
	presetSpec := flag.Bool("preset-spec", false, "with -preset: also download the API's OpenAPI spec into specs/ (GitHub: 12 MB file, ~160 MB RAM after a ~650 MB load peak; Intercom: 0.9 MB, version 2.14; other presets have no spec; answers endpoints no rule or stub covers)")
	maxBody := flag.Int64("max-body", server.DefaultMaxRequestBody>>20, "largest request body in MB; bigger ones get 413")
	serve := flag.Bool("serve", false, "deployed mode for shared test environments and load tests: stubs, specs and presets only (no -llm, -record, -import-har), admin writes need -admin-token, no requests.jsonl unless -journal-file; see docs/deploy.md")
	adminToken := flag.String("admin-token", os.Getenv("MOCKAPOT_ADMIN_TOKEN"), "require Authorization: Bearer <token> for admin changes (env MOCKAPOT_ADMIN_TOKEN)")
	journalSample := flag.Float64("journal-sample", 1, "share of requests kept in the journal, log and dashboard (1 = all, 0.01, 0 = none; counters and /__metrics stay exact)")
	journalFile := flag.String("journal-file", "auto", "append every kept request to this JSONL file; auto = <dir>/requests.jsonl, or none with -serve; \"\" = none")
	shutdownTimeout := flag.Duration("shutdown-timeout", 25*time.Second, "on SIGTERM/SIGINT: how long in-flight requests may finish")
	shutdownDelay := flag.Duration("shutdown-delay", 0, "on SIGTERM: keep serving this long after /__ready turns 503, so the load balancer stops sending first (0 when a preStop hook already waits)")
	logSecrets := flag.Bool("log-secrets", false, "keep Authorization, Cookie and API-key header values in the journal (default: redacted)")
	flag.Parse()
	if *serve {
		switch {
		case *useLLM:
			log.Fatal("-serve: no -llm (answers must be deterministic in a shared environment)")
		case *record != "":
			log.Fatal("-serve: no -record (it writes stubs and calls real APIs)")
		case *importHAR != "":
			log.Fatal("-serve: no -import-har (import into the mocks dir before deploying)")
		}
	} else {
		loadDotEnv(".env")
	}

	type presetPort struct{ name, addr string }
	var presetPorts []presetPort
	for _, name := range strings.Split(*presetName, ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		// "intercom:8081" also serves the preset on its own port, on the
		// -addr interface; "intercom:0.0.0.0:8081" names the address.
		if n, port, ok := strings.Cut(name, ":"); ok {
			name = n
			if !strings.Contains(port, ":") {
				port = hostOf(*addr) + ":" + port
			}
			presetPorts = append(presetPorts, presetPort{name, port})
		}
		wrote, err := preset.Apply(name, *dir, *presetSpec)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("preset %s: %d new files in %s", name, len(wrote), *dir)
	}
	stubs, err := stub.Open(*dir)
	if err != nil {
		log.Fatal(err)
	}
	jf := *journalFile
	if jf == "auto" {
		jf = filepath.Join(*dir, "requests.jsonl")
		if *serve {
			jf = "" // a deployed mock must not fill a disk, and its dir may be read-only
		}
	}
	jr, err := journal.New(500, jf)
	if err != nil {
		log.Fatal(err)
	}
	srv := &server.Server{Stubs: stubs, Journal: jr, Serve: *serve, AdminToken: *adminToken}
	if *journalSample < 0 || *journalSample > 1 {
		log.Fatal("-journal-sample must be between 0 and 1")
	}
	srv.SetJournalSample(*journalSample)

	files, _ := filepath.Glob(filepath.Join(*dir, "specs", "*"))
	for _, f := range files {
		if ext := strings.ToLower(filepath.Ext(f)); ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		sp, err := oas.Load(f)
		if err != nil {
			log.Fatal(err)
		}
		srv.Specs = append(srv.Specs, sp)
	}
	if *useLLM {
		if srv.LLM, err = llm.FromEnv(os.Getenv, *model); err != nil {
			log.Fatal(err)
		}
		if srv.LLM == nil {
			log.Fatal("-llm needs " + llm.EnvHelp + " (env or .env)")
		}
		log.Printf("llm: %s %s", srv.LLM.Provider, srv.LLM.Model)
	}
	if *proxyMode {
		if srv.CA, err = proxy.LoadOrCreate(filepath.Join(*dir, "ca")); err != nil {
			log.Fatal(err)
		}
		log.Printf("proxy: on; clients need HTTPS_PROXY=http://%s and to trust %s", *addr, filepath.Join(*dir, "ca", "ca.pem"))
	}
	lf, err := stub.ParseLatency(*latency)
	if err != nil {
		log.Fatal(err)
	}
	srv.Stubs.SetLatency(lf)
	cf, err := stub.ParseChaos(*chaos)
	if err != nil {
		log.Fatal(err)
	}
	srv.Stubs.SetChaos(cf)
	if *chaosSeed != 0 {
		srv.Stubs.SeedChaos(*chaosSeed)
	}
	if *record == "proxy" {
		if !*proxyMode {
			log.Fatal("-record proxy needs -proxy")
		}
		srv.RecordProxied = true
	} else if *record != "" {
		if srv.Target, err = url.Parse(*record); err != nil {
			log.Fatal(err)
		}
	}
	if srv.Res, err = resource.Open(*dir); err != nil {
		log.Fatal(err)
	}
	srv.Res.PublicHost = *publicHost
	srv.MaxRequestBody = *maxBody << 20
	srv.LogSecrets = *logSecrets
	srv.Git = &gitrepo.Handler{}
	if *gitStore {
		srv.Git.Root, _ = filepath.Abs(filepath.Join(*dir, "git"))
	}
	srv.Init(*useLLM, *hint)
	if *importHAR != "" {
		raw, err := os.ReadFile(*importHAR)
		if err != nil {
			log.Fatal(err)
		}
		n, skipped, err := srv.ImportHAR(raw, *harHost)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("har: %d stubs from %s, %d calls skipped (see POST /__admin/import/har for reasons)", n, *importHAR, skipped)
	}
	log.Printf("dashboard: http://localhost%s/__ui/", portOf(*addr))
	log.Printf("mockapot on %s: %d mappings, %d specs, llm=%v, record=%q", *addr, stubs.Len(), len(srv.Specs), *useLLM, *record)
	extra := map[string]http.Handler{}
	for _, pp := range presetPorts {
		if _, dup := extra[pp.addr]; dup || pp.addr == *addr {
			log.Fatalf("-preset %s: address %s is already used", pp.name, pp.addr)
		}
		prefix := preset.PathPrefix(pp.name)
		extra[pp.addr] = srv.PresetPort(prefix)
		log.Printf("preset %s on its own port: http://localhost%s/... = http://localhost%s%s/...", pp.name, portOf(pp.addr), portOf(*addr), prefix)
	}
	listen(srv, *addr, extra, *shutdownDelay, *shutdownTimeout)
}

// listen serves until SIGTERM/SIGINT, then: /__ready turns 503, after delay
// the listener closes, and in-flight requests get up to timeout to finish.
// Hijacked connections (proxy tunnels, faults) are not waited for.
// extra maps more addresses to their handlers (preset ports); they start
// and stop with the main one.
func listen(srv *server.Server, addr string, extra map[string]http.Handler, delay, timeout time.Duration) {
	hs := &http.Server{Addr: addr, Handler: srv, ReadHeaderTimeout: 30 * time.Second}
	hs.RegisterOnShutdown(srv.StartShutdown) // close dashboard feeds, or Shutdown waits for them
	all := []*http.Server{hs}
	for a, h := range extra {
		all = append(all, &http.Server{Addr: a, Handler: h, ReadHeaderTimeout: 30 * time.Second})
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	errc := make(chan error, len(all))
	for _, x := range all {
		go func() { errc <- x.ListenAndServe() }()
	}
	select {
	case err := <-errc:
		log.Fatal(err)
	case <-ctx.Done():
	}
	stop() // a second signal kills at once
	srv.SetReady(false)
	log.Printf("shutting down: ready=false, waiting %v, then up to %v for in-flight requests", delay, timeout)
	time.Sleep(delay)
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	failed := false
	for _, x := range all {
		if err := x.Shutdown(sctx); err != nil {
			log.Printf("shutdown %s: %v (requests still running were cut)", x.Addr, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
	log.Print("shutdown: clean")
}

// loadDotEnv sets KEY=VALUE lines from path unless already set in the env.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || strings.HasPrefix(k, "#") || os.Getenv(k) != "" {
			continue
		}
		os.Setenv(k, strings.Trim(v, `"'`))
	}
}

// hostOf is the interface part of an address: "127.0.0.1" of
// "127.0.0.1:8080", "" of ":8080".
func hostOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[:i]
	}
	return ""
}

func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i:]
	}
	return addr
}
