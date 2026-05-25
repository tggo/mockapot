package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type hookTarget struct {
	*httptest.Server
	mu   sync.Mutex
	got  []string
	at   []time.Time
	hdrs []http.Header
}

func newHookTarget(t *testing.T, status int) *hookTarget {
	h := &hookTarget{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got = append(h.got, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		h.at = append(h.at, time.Now())
		h.hdrs = append(h.hdrs, r.Header.Clone())
		h.mu.Unlock()
		w.WriteHeader(status)
		io.WriteString(w, "thanks")
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hookTarget) wait(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < 300; i++ {
		h.mu.Lock()
		k := len(h.got)
		h.mu.Unlock()
		if k >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("webhook target got %d calls, want %d", len(h.got), n)
}

func waitJournal(t *testing.T, s *Server, source string) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if len(s.Journal.List(source, 1)) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s entry in the journal", source)
}

func TestWebhookTemplatedAfterDelay(t *testing.T) {
	tgt := newHookTarget(t, 200)
	s := stubServer(t, `{"request": {"method": "POST", "urlPath": "/v1/checkout/sessions"},
	  "response": {"status": 200, "jsonBody": {"id": "cs_1"}},
	  "serveEventListeners": [{"name": "webhook", "parameters": {
	    "url": "`+tgt.URL+`/hooks/{{request.query.acct}}",
	    "headers": {"Stripe-Signature": "t=1,v1={{sha1 request.body}}"},
	    "jsonBody": {"type": "checkout.session.completed", "data": {"customer": "{{jsonPath request.body '$.customer'}}"}},
	    "delay": {"type": "fixed", "milliseconds": 150}}}]}`)

	start := time.Now()
	rr := call(s, "POST", "/v1/checkout/sessions?acct=a1", `{"customer":"cus \"9\""}`, nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "cs_1") {
		t.Fatalf("stub: %d %s", rr.Code, rr.Body.String())
	}
	tgt.wait(t, 1)
	want := `POST /hooks/a1 {"type":"checkout.session.completed","data":{"customer":"cus \"9\""}}`
	if tgt.got[0] != want {
		t.Fatalf("got  %s\nwant %s", tgt.got[0], want)
	}
	if d := tgt.at[0].Sub(start); d < 150*time.Millisecond {
		t.Fatalf("sent after %v, want >= 150ms", d)
	}
	if ct, sig := tgt.hdrs[0].Get("Content-Type"), tgt.hdrs[0].Get("Stripe-Signature"); ct != "application/json" || !strings.HasPrefix(sig, "t=1,v1=") || len(sig) != len("t=1,v1=")+40 {
		t.Fatalf("headers: %q %q", ct, sig)
	}

	waitJournal(t, s, "webhook")
	all := s.Journal.All()
	trigger, hook := all[0], all[1]
	if trigger.Source != "stub" || !strings.Contains(trigger.Detail, "1 webhook(s) queued") {
		t.Fatalf("trigger: %+v", trigger)
	}
	if hook.Source != "webhook" || hook.Status != 200 || hook.RespBody != "thanks" || hook.URI != tgt.URL+"/hooks/a1" || hook.Mapping != "a.json" {
		t.Fatalf("webhook entry: %+v", hook)
	}
}

func TestWebhookFailureJournaledNoRetry(t *testing.T) {
	s := stubServer(t, `{"request": {"urlPath": "/x"}, "response": {"status": 204},
	  "serveEventListeners": [{"name": "webhook", "parameters": {"url": "http://127.0.0.1:1/down", "body": "x"}}]}`)
	if rr := call(s, "GET", "/x", "", nil); rr.Code != 204 {
		t.Fatalf("%d", rr.Code)
	}
	waitJournal(t, s, "webhook")
	time.Sleep(100 * time.Millisecond)
	hooks := s.Journal.List("webhook", 10)
	if len(hooks) != 1 || hooks[0].Status != 0 || !strings.Contains(hooks[0].Detail, "webhook failed") {
		t.Fatalf("%+v", hooks)
	}
}

func TestWebhookValidated(t *testing.T) {
	s := stubServer(t)
	for _, m := range []string{
		`{"request":{"urlPath":"/a"},"response":{"status":200},"serveEventListeners":[{"name":"callback","parameters":{"url":"http://x/"}}]}`,
		`{"request":{"urlPath":"/a"},"response":{"status":200},"serveEventListeners":[{"name":"webhook","parameters":{}}]}`,
		`{"request":{"urlPath":"/a"},"response":{"status":200},"serveEventListeners":[{"name":"webhook","parameters":{"url":"localhost:3000/hook"}}]}`,
		`{"request":{"urlPath":"/a"},"response":{"status":200},"serveEventListeners":[{"name":"webhook","parameters":{"url":"http://x/","delay":{"type":"uniform","lower":5,"upper":1}}}]}`,
	} {
		if rr := do(s, "POST", "/__admin/mappings", m); rr.Code != 400 {
			t.Errorf("%s: %d %s", m, rr.Code, rr.Body.String())
		}
	}
	ok := `{"request":{"urlPath":"/a"},"response":{"status":200},"serveEventListeners":[{"name":"webhook","parameters":{"url":"{{request.headers.X-Callback}}"}}]}`
	if rr := do(s, "POST", "/__admin/mappings", ok); rr.Code != 200 && rr.Code != 201 {
		t.Errorf("templated url must be accepted: %d %s", rr.Code, rr.Body.String())
	}
}

// A 204 stub used to be journaled as "error 500" while the client got 204.
func TestStub204NotAnError(t *testing.T) {
	s := stubServer(t, `{"request": {"urlPath": "/gone"}, "response": {"status": 204}}`)
	if rr := call(s, "DELETE", "/gone", "", nil); rr.Code != 204 {
		t.Fatalf("%d", rr.Code)
	}
	if e := s.Journal.List("", 1)[0]; e.Source != "stub" || e.Status != 204 {
		t.Fatalf("journal: %s %d %s", e.Source, e.Status, e.Detail)
	}
}
