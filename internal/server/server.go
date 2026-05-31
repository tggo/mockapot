// Package server answers each request from the first source that can:
//
//  1. a stub (WireMock mapping file)            — hand-written or recorded
//  2. record mode (Target set): proxy the real API, save the answer as a stub
//  3. the LLM, if on         — invented, then SAVED as a stub
//  4. an OpenAPI operation                      — example / schema data
//  5. 404 with a JSON explanation
//
// With an OpenAPI match and the LLM on, the LLM answers but is handed the
// schema so its body still fits it. Every request goes to the journal.
// /__admin/* is the control API (admin.go), /__ui/ the dashboard.
package server

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tggo/mockapot/internal/gitrepo"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/resource"
	"io"
	"log"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/llm"
	"github.com/tggo/mockapot/internal/oas"
	"github.com/tggo/mockapot/internal/proxy"
	"github.com/tggo/mockapot/internal/stub"
)

type Server struct {
	Stubs  *stub.Store
	Specs  []*oas.Spec
	LLM    *llm.Client // nil = not configured (no key)
	Target *url.URL    // non-nil = record mode
	// CA turns on proxy mode (CONNECT + HTTPS interception); nil = off.
	CA *proxy.CA
	// RecordProxied: in proxy mode, record each request from the host it was sent to.
	RecordProxied bool
	Journal       *journal.Journal
	Res           *resource.Store // stateful collections; nil = none
	Git           *gitrepo.Handler
	// BeforeSave, when set, may change a recorded stub before it is written
	// (the Go test package redacts secrets with it).
	BeforeSave func(*stub.Mapping)
	// Sessions, when set (-session), keeps the state under <dir>/sessions; see session.go.
	Sessions *Sessions
	// MaxRequestBody caps a request body (0 = DefaultMaxRequestBody).
	MaxRequestBody int64
	// LogSecrets keeps Authorization, Cookie and API-key headers in the journal as sent.
	LogSecrets bool // git smart-HTTP; nil = git paths fall through like any other

	// Serve is the deployed mode (-serve): no LLM, no recording, admin writes
	// only with AdminToken. See docs/deploy.md.
	Serve bool
	// AdminToken, when set, is required (Authorization: Bearer) for every
	// admin request that changes something.
	AdminToken    string
	ready         atomic.Bool
	stopOnce      sync.Once
	stop          chan struct{} // closed by StartShutdown
	journalSample float64       // see SetJournalSample; set to 1 by Init when unset
	sampleSet     bool
	metrics       metrics

	cfgMu   sync.RWMutex
	llmOn   bool
	llmHint string

	llmLocks keyLocks // per request: identical ones wait and hit the saved stub, others run in parallel
	start    time.Time
	admin    http.Handler
}

// Init must be called once before serving.
func (s *Server) Init(llmOn bool, hint string) {
	s.llmOn, s.llmHint = llmOn && s.LLM != nil, hint
	s.start = time.Now()
	if !s.sampleSet {
		s.journalSample = 1
	}
	s.ready.Store(true)
	s.stop = make(chan struct{})
	if s.Journal == nil {
		s.Journal, _ = journal.New(500, "")
	}
	s.admin = s.adminRoutes()
}

// outcome is what a handler reports about how it answered.
type outcome struct {
	source, mapping, detail string
	preset                  string // preset whose stub or rule answered
	llmMS                   float64
	delayMS                 float64 // injected by the stub (after -latency)
	chaos                   bool    // a chaos rule answered instead of the stub
	hints                   []journal.Hint
	webhooks                []stub.WebhookCall // sent once this request is journaled
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.tunnel(w, r)
		return
	}
	if !proxied(r) {
		switch r.URL.Path {
		case "/__health": // alive: the process answers
			writeJSON(w, 200, map[string]string{"status": "ok"})
			return
		case "/__ready": // stubs loaded and not shutting down
			if !s.ready.Load() {
				writeJSON(w, 503, map[string]string{"status": "not ready"})
				return
			}
			writeJSON(w, 200, map[string]string{"status": "ready"})
			return
		case "/__metrics":
			s.metrics.write(w)
			return
		}
	}
	// A session switch waits for the requests in flight, so they hold the lock
	// for reading. Not the probes above (they must answer while a switch waits)
	// and not the dashboard's event stream (it stays open for hours: a switch
	// would wait for it, and every new request would queue behind the switch).
	if s.Sessions != nil && !sessionWrite(r) && !(r.URL.Path == "/__admin/events" && !proxied(r)) {
		s.Sessions.mu.RLock()
		defer s.Sessions.mu.RUnlock()
	}
	// A request through the proxy is for another host: never the admin API.
	if !proxied(r) && (strings.HasPrefix(r.URL.Path, "/__admin/") || strings.HasPrefix(r.URL.Path, "/__ui") ||
		r.URL.Path == "/llm.md" || r.URL.Path == "/llms.md") {
		// Only the API needs it: the dashboard page and llm.md are static and
		// must open from a link on another site.
		if strings.HasPrefix(r.URL.Path, "/__admin/") && crossSite(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-site request to the admin API refused"})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__admin/") && !s.adminWriteAllowed(r) {
			msg := "admin writes are off in -serve mode: start with -admin-token and send Authorization: Bearer <token>"
			if s.AdminToken != "" {
				msg = "admin write needs Authorization: Bearer <admin token>"
			}
			writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
			return
		}
		s.admin.ServeHTTP(w, r)
		return
	}
	// Not through the proxy: there the page has the real site's origin, cannot
	// reach /__admin/, and a browser test needs its scripts and cookies.
	if !proxied(r) {
		w.Header().Set("Content-Security-Policy", sandbox)
	}
	if r.URL.Path == "/favicon.ico" { // browsers ask for it; never worth an LLM call
		w.WriteHeader(http.StatusNoContent)
		return
	}
	start := time.Now()
	// Read the whole body, up to MaxRequestBody: it is forwarded as is
	// (record mode) and a git pack easily passes 1 MB. Only the journal copy
	// is cut to journal.MaxBody. A body over the limit is a 413 and a broken
	// upload a 400: never answer from half a request.
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	out := &outcome{}
	body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, s.maxRequestBody()))
	r.Body = io.NopCloser(bytes.NewReader(body))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		out.source, out.detail = "error", fmt.Sprintf("request body over %d bytes (-max-body)", tooBig.Limit)
		writeJSON(rec, http.StatusRequestEntityTooLarge, map[string]string{"mockapot": out.detail})
	case err != nil:
		out.source, out.detail = "error", "reading request body: "+err.Error()
		writeJSON(rec, http.StatusBadRequest, map[string]string{"mockapot": out.detail})
	default:
		s.answer(rec, r, body, out)
	}

	e := &journal.Entry{
		Time: start, Method: r.Method, URI: r.URL.RequestURI(), Host: r.Host, Remote: r.RemoteAddr,
		ReqHeaders: redact(r.Header, s.LogSecrets), ReqSize: len(body),
		Source: out.source, Mapping: out.mapping, Detail: out.detail, Preset: out.preset,
		Status: rec.status, RespHeaders: redact(w.Header(), s.LogSecrets), RespSize: rec.n,
		Truncated:  len(body) > journal.MaxBody || rec.n > journal.MaxBody,
		DurationMS: ms(time.Since(start)), LLMMS: out.llmMS, DelayMS: out.delayMS, Chaos: out.chaos, Hints: out.hints,
	}
	if proxied(r) {
		e.Proxied = r.URL.Scheme
	}
	s.logEvent(r, start, rec.status, out)
	s.metrics.observe(e.Source, e.Mapping, e.Status, e.DurationMS/1000, e.Chaos)
	if !s.sampled() {
		s.Journal.Count(e.Source) // counters stay exact; the entry is dropped
	} else {
		e.ReqBody, e.ReqBodyEnc = journal.Body(body)
		e.RespBody, e.RespBodyEnc = journal.Body(rec.body.Bytes())
		s.Journal.Add(e)
		log.Printf("%-4s %d %s %s %.0fms %s %s", e.Source, e.Status, e.Method, e.URI, e.DurationMS, e.Mapping, e.Detail)
	}
	if len(out.webhooks) > 0 {
		go s.sendWebhooks(out.webhooks, out.mapping)
	}
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request, body []byte, out *outcome) {
	// With -git-store, GitHub's git-data and contents calls work on the real
	// bare repo; they come before stubs so the preset's static answers do
	// not hide the repo.
	if s.Git != nil {
		if res, ok := s.Git.REST(r, body); ok {
			out.source, out.detail = "git", res.Note
			if res.RawType != "" {
				w.Header().Set("Content-Type", res.RawType)
				w.WriteHeader(res.Status)
				w.Write(res.Raw)
				return
			}
			writeJSON(w, res.Status, res.Body)
			return
		}
	}
	// Backstage's repositories query: answered from the repos, before the
	// preset's catch-all GraphQL stub hides it.
	if s.Res != nil {
		if res, ok := s.githubGraphQL(r, body); ok {
			out.source, out.mapping, out.detail, out.preset = "state", res.Rule, res.Note, presetOf(res.Rule, "-")
			writeJSON(w, res.Status, res.Body)
			return
		}
	}
	if m := s.Stubs.Find(r, body); m != nil && m.Response.Prompt != "" {
		s.fromPrompt(w, r, body, m, out)
		return
	} else if m != nil && m.Response.ProxyBaseURL != "" {
		out.mapping = baseName(m.File())
		s.forward(w, r, m.Response, out)
		return
	} else if m != nil {
		out.source, out.mapping, out.preset = "stub", baseName(m.File()), presetOf(m.Name, " preset: ")
		wr, err := s.Stubs.Write(w, r, body, m)
		out.delayMS, out.chaos = ms(wr.Delay), wr.Chaos != ""
		if wr.Chaos != "" {
			out.detail = wr.Chaos
		}
		if err != nil && (errors.Is(err, stub.ErrFault) || r.Context().Err() != nil) {
			// A fault or a client that left: nothing more to send. Keep the
			// chaos rule name when chaos caused it.
			out.detail = strings.TrimPrefix(out.detail+"; ", "; ") + err.Error()
			if rec, ok := w.(*recorder); ok {
				rec.status = 0
			}
		} else if err != nil {
			out.source, out.detail = "error", err.Error()
			http.Error(w, err.Error(), 500)
			return
		}
		// Rendered now, while r is valid; sent after this response. A chaos
		// answer or a fault is a failed call: its webhooks do not fire.
		if wr.Chaos != "" || err != nil {
			return
		}
		if out.webhooks = m.Webhooks(r, body); len(out.webhooks) > 0 {
			out.detail = strings.TrimPrefix(out.detail+"; ", "; ") + fmt.Sprintf("%d webhook(s) queued", len(out.webhooks))
		}
		return
	}
	if s.Res != nil {
		res, ok := s.githubBefore(r, body)
		if !ok {
			if res, ok = s.Res.Handle(r, body); ok {
				s.githubAfter(r, body, &res)
			}
		}
		if ok {
			out.source, out.mapping, out.detail = "state", res.Rule, res.Note
			out.preset = presetOf(res.Rule, "-")
			if res.Body == nil {
				w.WriteHeader(res.Status)
			} else {
				writeJSON(w, res.Status, res.Body)
			}
			return
		}
	}
	if _, _, ok := gitrepo.Repo(r); ok && s.Git != nil {
		out.source = "git"
		note, err := s.Git.Serve(w, r, body)
		out.detail = note
		if err != nil {
			out.source, out.detail = "error", "git: "+err.Error()
		}
		return
	}
	if s.Target != nil && !proxied(r) {
		s.record(w, r, body, s.Target, out)
		return
	}
	if s.RecordProxied && proxied(r) {
		s.record(w, r, body, &url.URL{Scheme: r.URL.Scheme, Host: r.URL.Host}, out)
		return
	}
	match := s.findSpec(r)
	// An example written into the spec is the author's intent: it beats the LLM.
	if match != nil && match.Example != nil {
		s.fromSpec(w, r, match, out)
		return
	}
	if on, _ := s.Config(); on {
		s.fromLLM(w, r, body, match, out)
		return
	}
	if match != nil {
		s.fromSpec(w, r, match, out)
		return
	}
	out.source = "miss"
	out.hints = s.Stubs.Nearest(r, body, 3)
	miss := map[string]any{
		"mockapot": "no stub, no OpenAPI operation, LLM off",
		"request":  r.Method + " " + r.URL.RequestURI(),
	}
	if len(out.hints) > 0 {
		miss["nearest"] = out.hints
		out.detail = "nearest: " + out.hints[0].Stub
	}
	writeJSON(w, http.StatusNotFound, miss)
}

// ImportHAR is HAR import for the command line (-import-har).
func (s *Server) ImportHAR(raw []byte, pinHost bool) (int, int, error) {
	files, skipped, err := s.importHAR(raw, pinHost)
	return len(files), len(skipped), err
}

// StartShutdown ends long-lived admin streams (dashboard feeds), which
// http.Server.Shutdown would otherwise wait for until its deadline.
// Register it with http.Server.RegisterOnShutdown.
func (s *Server) StartShutdown() {
	s.stopOnce.Do(func() {
		if s.stop != nil { // nil when Init never ran
			close(s.stop)
		}
	})
}

func (s *Server) stopping() <-chan struct{} { return s.stop }

// SetReady flips /__ready: true once stubs are loaded, false when shutting
// down so the load balancer stops sending before the listener closes.
func (s *Server) SetReady(v bool) { s.ready.Store(v) }

// SetJournalSample keeps this share of requests in the journal, the log and
// the dashboard feed: 1 = all (default), 0.01 = one in a hundred, 0 = none
// (counters and metrics stay exact). Call before Init.
func (s *Server) SetJournalSample(f float64) { s.journalSample, s.sampleSet = f, true }

// sampled decides whether this request goes into the journal and the log.
func (s *Server) sampled() bool {
	switch {
	case s.journalSample >= 1:
		return true
	case s.journalSample <= 0:
		return false
	}
	return mrand.Float64() < s.journalSample
}

// adminWriteAllowed: reads are always allowed; a change needs the token when
// one is set, and is refused in -serve mode without one.
func (s *Server) adminWriteAllowed(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	// Verification is a read, even though WireMock made it a POST.
	if r.Method == http.MethodPost && (r.URL.Path == "/__admin/requests/count" || r.URL.Path == "/__admin/requests/find") {
		return true
	}
	if s.AdminToken != "" {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		return ok && subtle.ConstantTimeCompare([]byte(got), []byte(s.AdminToken)) == 1
	}
	return !s.Serve
}

// Mode says in words where unknown requests go: shown in /__admin/status,
// the dashboard and llm.md, so nobody mistakes a recorder for a mock.
func (s *Server) Mode() string {
	m := "mock"
	if s.Serve {
		m = "serve (deployed: stubs only)"
	}
	switch {
	case s.Target != nil:
		m = "record → " + s.Target.String()
	case s.RecordProxied:
		m = "record → each request's real host (proxy)"
	}
	if s.CA != nil {
		m += " · proxy mode (HTTPS_PROXY)"
	}
	if l := s.Stubs.Latency(); l != 1 {
		m += " · latency " + stub.LatencyName(l)
	}
	if c := s.Stubs.Chaos(); c != 0 {
		m += " · chaos " + stub.ChaosName(c)
	}
	return m
}

// Config returns whether the LLM is on and its hint.
func (s *Server) Config() (bool, string) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.llmOn, s.llmHint
}

func (s *Server) findSpec(r *http.Request) *oas.Match {
	for _, sp := range s.Specs {
		if m, ok := sp.Find(r); ok {
			return m
		}
	}
	return nil
}

func (s *Server) fromSpec(w http.ResponseWriter, r *http.Request, m *oas.Match, out *outcome) {
	if out.source == "" {
		out.source = "spec"
	}
	out.detail = strings.TrimSpace(out.detail + " " + m.Spec.Name + " " + m.Path)
	b, err := m.Body(r)
	if err != nil {
		out.source = "error"
		http.Error(w, err.Error(), 500)
		return
	}
	if b == nil {
		w.WriteHeader(m.Status)
		return
	}
	ct := m.MediaType // the spec's own type, e.g. application/vnd.github+json
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(m.Status)
	w.Write(b)
}

func (s *Server) fromLLM(w http.ResponseWriter, r *http.Request, body []byte, match *oas.Match, out *outcome) {
	host := ""
	if proxied(r) {
		host = r.URL.Hostname() // the same path on two APIs is two answers
	}
	unlock := s.llmLocks.lock(host + " " + r.Method + " " + r.URL.RequestURI() + " " + bodyKey(body))
	defer unlock()
	// Another request may have created the stub while we waited.
	if m := s.Stubs.Find(r, body); m != nil {
		out.source, out.mapping = "stub", baseName(m.File())
		s.Stubs.Write(w, r, body, m)
		return
	}
	_, hint := s.Config()
	in := llm.Input{Method: r.Method, URI: r.URL.RequestURI(), Body: string(body), Hint: hint,
		Headers: map[string]string{"Host": r.Host}}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		in.Headers["Content-Type"] = ct
	}
	if match != nil && match.Schema != nil {
		sch, _ := json.Marshal(match.Schema)
		in.Schema = string(sch)
		out.detail = "schema " + match.Spec.Name + " " + match.Path
	}
	if match != nil {
		in.Status = match.Status
	}
	t := time.Now()
	res, err := s.LLM.Respond(r.Context(), in)
	out.llmMS = ms(time.Since(t))
	if err != nil {
		out.detail = "llm failed: " + err.Error()
		if match != nil { // the spec can still answer
			out.source = "spec"
			s.fromSpec(w, r, match, out)
			return
		}
		out.source = "error"
		writeJSON(w, http.StatusBadGateway, map[string]string{"mockapot": "llm failed: " + err.Error()})
		return
	}
	m := &stub.Mapping{
		Name:     "llm " + r.Method + " " + r.URL.RequestURI(),
		Request:  stub.Request{Method: r.Method, Host: host, URL: r.URL.RequestURI(), BodyPatterns: sameBody(body)},
		Response: stub.Response{Status: res.Status, Headers: res.Headers},
	}
	if len(res.Body) > 0 && string(res.Body) != "null" {
		m.Response.JSONBody = res.Body
	}
	out.source = "llm"
	if res.Status >= 500 { // a made-up server error is not worth freezing
		out.detail = strings.TrimSpace(out.detail + " (5xx not saved)")
		s.Stubs.Write(w, r, body, m)
		return
	}
	path, err := s.Stubs.Save("llm", m)
	if err != nil {
		out.detail = strings.TrimSpace(out.detail + " save failed: " + err.Error())
	}
	out.mapping = baseName(path)
	s.Stubs.Write(w, r, body, m)
}

// record proxies to the real API and saves the answer as a stub.
func (s *Server) record(w http.ResponseWriter, r *http.Request, body []byte, target *url.URL, out *outcome) {
	out.source, out.detail = "rec", target.String()
	rp := httputil.NewSingleHostReverseProxy(target)
	// Never through HTTPS_PROXY: that may well point back at us.
	rp.Transport = upstream
	base := rp.Director
	rp.Director = func(q *http.Request) { base(q); q.Host = target.Host; q.Header.Del("Accept-Encoding") }
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		out.source, out.detail = "error", "proxy: "+err.Error()
		writeJSON(w, http.StatusBadGateway, map[string]string{"mockapot": out.detail})
	}
	rp.ModifyResponse = func(resp *http.Response) error {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		m := exchangeStub("rec", r.Method, r.URL.RequestURI(), body, resp.StatusCode, resp.Header, b)
		if proxied(r) {
			m.Request.Host = r.URL.Hostname() // several APIs share one mocks dir
		}
		if s.BeforeSave != nil {
			s.BeforeSave(m)
		}
		path, err := s.Stubs.Save("rec", m)
		if err != nil {
			out.detail += " save failed: " + err.Error()
		}
		out.mapping = baseName(path)
		return nil
	}
	rp.ServeHTTP(w, r)
}

// upstream reaches real APIs (record mode, proxyBaseUrl stubs). Never
// through HTTPS_PROXY: that may well point back at us.
var upstream = &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 90 * time.Second}

// forward answers from the real API a proxyBaseUrl stub names, without
// saving anything: partial mocking, with specific stubs above a catch-all.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, resp stub.Response, out *outcome) {
	target, err := url.Parse(resp.ProxyBaseURL) // checked when added through the API; a hand-edited file may not be
	if err != nil || target.Host == "" {
		out.source, out.detail = "error", fmt.Sprintf("proxyBaseUrl %q: not an http(s) URL", resp.ProxyBaseURL)
		writeJSON(w, http.StatusBadGateway, map[string]string{"mockapot": out.detail})
		return
	}
	out.source = "proxy"
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = upstream
	base := rp.Director
	rp.Director = func(q *http.Request) {
		base(q)
		q.Host = target.Host
		q.Header.Del("Accept-Encoding") // a readable body in the journal, as in record mode
		for _, k := range resp.RemoveProxyRequestHeaders {
			q.Header.Del(k)
		}
		for k, v := range resp.AdditionalProxyRequestHeaders {
			q.Header.Set(k, v)
		}
		out.detail = q.URL.String()
	}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		out.source, out.detail = "error", "proxyBaseUrl: "+err.Error()
		writeJSON(w, http.StatusBadGateway, map[string]string{"mockapot": out.detail})
	}
	rp.ServeHTTP(w, r)
}

// recorder passes the response through and keeps a copy for the journal.
type recorder struct {
	http.ResponseWriter
	status int
	n      int // bytes written in total
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *recorder) Write(b []byte) (int, error) {
	r.n += len(b)
	if room := journal.MaxBody + 1 - r.body.Len(); room > 0 {
		r.body.Write(b[:min(len(b), room)])
	}
	return r.ResponseWriter.Write(b)
}

// Hijack lets a stub fault take over the connection.
func (r *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := r.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("connection cannot be hijacked")
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// DefaultMaxRequestBody is large enough for a git push of a small repo.
const DefaultMaxRequestBody = 64 << 20

func (s *Server) maxRequestBody() int64 {
	if s.MaxRequestBody > 0 {
		return s.MaxRequestBody
	}
	return DefaultMaxRequestBody
}

// sameBody pins a saved stub to the request body, so different POSTs to one
// URL (GraphQL, search endpoints) get their own answers. JSON compares as
// JSON (key order and spacing do not matter); other text exactly; binary and
// empty bodies are not pinned.
// exchangeStub turns one request and its real answer into a stub: exact
// URL, the request body pinned, status, response headers and body. Record
// mode and HAR import both use it, so a recorded and an imported call look
// the same.
func exchangeStub(kind, method, uri string, reqBody []byte, status int, headers http.Header, respBody []byte) *stub.Mapping {
	m := &stub.Mapping{
		Name:     kind + " " + method + " " + uri,
		Request:  stub.Request{Method: method, URL: uri, BodyPatterns: sameBody(reqBody)},
		Response: stub.Response{Status: status, Headers: keptHeaders(headers)},
	}
	contentType := headers.Get("Content-Type")
	switch {
	case json.Valid(respBody) && strings.Contains(contentType, "json"):
		m.Response.JSONBody = respBody
	case !journal.IsText(respBody):
		m.Response.Base64Body = base64.StdEncoding.EncodeToString(respBody)
	default:
		m.Response.Body = string(respBody)
	}
	return m
}

// droppedHeaders do not belong in a saved answer: connection-level ones,
// encoding and length (the saved body is decoded and mockapot sets the
// length), and Date (stale the moment it is saved).
var droppedHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Transfer-Encoding": true, "Upgrade": true, "Te": true,
	"Trailer": true, "Trailers": true, "Proxy-Connection": true, "Proxy-Authenticate": true,
	"Content-Encoding": true, "Content-Length": true, "Date": true, "Alt-Svc": true,
}

// keptHeaders is what a saved stub answers with: everything a client may
// read (Location, Link, ETag, Cache-Control, CORS, X-RateLimit-*...), minus
// droppedHeaders, HTTP/2 pseudo headers and credentials (Set-Cookie: stubs
// get committed). Repeated values are joined with ", ".
func keptHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vs := range h {
		ck := http.CanonicalHeaderKey(k)
		if strings.HasPrefix(k, ":") || droppedHeaders[ck] || strings.HasPrefix(ck, "Proxy-") || journal.SecretHeader(ck) || len(vs) == 0 {
			continue
		}
		out[ck] = strings.Join(vs, ", ")
	}
	return out
}

func sameBody(body []byte) []stub.BodyPattern {
	if len(bytes.TrimSpace(body)) == 0 || !journal.IsText(body) {
		return nil
	}
	if json.Valid(body) {
		return []stub.BodyPattern{{EqualToJSON: json.RawMessage(body)}}
	}
	s := string(body)
	return []stub.BodyPattern{{EqualTo: &s}}
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// keyLocks is a mutex per key, dropped when nobody holds or waits for it.
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	sync.Mutex
	refs int
}

func (k *keyLocks) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyLock{}
	}
	l := k.m[key]
	if l == nil {
		l = &keyLock{}
		k.m[key] = l
	}
	l.refs++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

func bodyKey(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:8])
}

// presetOf names the preset a stub or rule came from. Preset stubs are named
// "<preset> preset: ...", preset rules "<preset>-..."; a renamed stub simply
// loses its label.
func presetOf(name, sep string) string {
	for _, p := range preset.Names() {
		if strings.HasPrefix(name, p+sep) {
			return p
		}
	}
	return ""
}
