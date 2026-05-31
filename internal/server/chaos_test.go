package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

const chaosStub = `{"request":{"urlPath":"/c"},"response":{"status":200,"body":"ok",
  "chaos":[{"rate":0.02,"status":429,"headers":{"Retry-After":"2"},"jsonBody":{"error":"slow down"}}]}}`

// 10 000 calls at rate 0.02: the 429 count must sit in the binomial 99%
// interval (200 ± 2.576·√196 ≈ 164..236).
func TestChaosRate(t *testing.T) {
	s := stubServer(t, chaosStub)
	// Seeded, so the test cannot flake; the bound still checks the rate.
	if rr := do(s, "POST", "/__admin/chaos", `{"chaos":"on","seed":7}`); rr.Code != 200 {
		t.Fatal(rr.Body.String())
	}
	n429 := 0
	for range 10000 {
		rr := call(s, "GET", "/c", "", nil)
		switch {
		case rr.Code == 429:
			n429++
			if rr.Header().Get("Retry-After") != "2" || rr.Body.String() != `{"error":"slow down"}` {
				t.Fatalf("429 shape: %v %s", rr.Header(), rr.Body.String())
			}
		case rr.Code != 200 || rr.Body.String() != "ok":
			t.Fatalf("normal answer: %d %s", rr.Code, rr.Body.String())
		}
	}
	if n429 < 164 || n429 > 236 {
		t.Fatalf("429s: %d of 10000", n429)
	}
	e := s.Journal.List("", 1)[0]
	if e.Source != "stub" {
		t.Fatalf("source %s", e.Source)
	}
	var chaosSeen bool
	for _, e := range s.Journal.List("", 500) {
		if e.Chaos && e.Detail == "chaos: 429" && e.Status == 429 {
			chaosSeen = true
		}
	}
	if !chaosSeen {
		t.Fatal("no journal entry marked chaos")
	}
}

func TestChaosOffByDefaultAndSeeded(t *testing.T) {
	s := stubServer(t, chaosStub)
	for range 1000 {
		if rr := call(s, "GET", "/c", "", nil); rr.Code != 200 {
			t.Fatalf("chaos off by default, got %d", rr.Code)
		}
	}
	seq := func() string {
		do(s, "POST", "/__admin/chaos", `{"chaos":"x10","seed":42}`)
		var b strings.Builder
		for range 200 {
			if call(s, "GET", "/c", "", nil).Code == 429 {
				b.WriteByte('x')
			} else {
				b.WriteByte('.')
			}
		}
		return b.String()
	}
	a, b := seq(), seq()
	if a != b || !strings.Contains(a, "x") {
		t.Fatalf("seeded sequences differ or empty:\n%s\n%s", a, b)
	}
	if st := do(s, "GET", "/__admin/status", "").Body.String(); !strings.Contains(st, `"chaos": "x10"`) || !strings.Contains(st, "· chaos x10") {
		t.Fatalf("status: %s", st)
	}
}

// Faults and hang through a real connection.
func TestChaosFaultAndHang(t *testing.T) {
	s := stubServer(t,
		`{"request":{"urlPath":"/reset"},"response":{"status":200,"chaos":[{"rate":1,"fault":"CONNECTION_RESET_BY_PEER"}]}}`,
		`{"request":{"urlPath":"/hang"},"response":{"status":200,"chaos":[{"rate":1,"hang":true}]}}`)
	s.Stubs.SetChaos(1)
	ts := httptest.NewServer(s)
	defer ts.Close()
	if _, err := http.Get(ts.URL + "/reset"); err == nil {
		t.Fatal("reset: want a connection error")
	}
	before := runtime.NumGoroutine()
	for range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/hang", nil)
		start := time.Now()
		_, err := http.DefaultClient.Do(req)
		cancel()
		if err == nil || time.Since(start) > time.Second {
			t.Fatalf("hang: err %v after %v", err, time.Since(start))
		}
	}
	time.Sleep(300 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+5 {
		t.Fatalf("goroutines leak: %d before, %d after 20 hangs", before, after)
	}
}

func TestChaosValidated(t *testing.T) {
	s := stubServer(t)
	for _, c := range []string{
		`[{"rate":0,"status":500}]`,
		`[{"rate":1.5,"status":500}]`,
		`[{"rate":0.6,"status":500},{"rate":0.6,"status":503}]`,
		`[{"rate":0.1}]`,
		`[{"rate":0.1,"status":500,"hang":true}]`,
		`[{"rate":0.1,"status":42}]`,
		`[{"rate":0.1,"fault":"BOOM"}]`,
		`[{"rate":0.1,"stauts":500}]`,
	} {
		m := `{"request":{"urlPath":"/a"},"response":{"status":200,"chaos":` + c + `}}`
		if rr := do(s, "POST", "/__admin/mappings", m); rr.Code != 400 {
			t.Errorf("%s: %d %s", c, rr.Code, rr.Body.String())
		}
	}
	for _, bad := range []string{`{"chaos":"maybe"}`, `{"chaos":"x0"}`} {
		if rr := do(s, "POST", "/__admin/chaos", bad); rr.Code != 400 {
			t.Errorf("%s: %d", bad, rr.Code)
		}
	}
}

// A seed alone keeps chaos on; an empty body or "" is a 400.
func TestChaosSeedOnlyKeepsFactor(t *testing.T) {
	s := stubServer(t, chaosStub)
	do(s, "POST", "/__admin/chaos", `{"chaos":"x2"}`)
	if rr := do(s, "POST", "/__admin/chaos", `{"seed":42}`); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"x2"`) {
		t.Fatalf("seed only: %d %s", rr.Code, rr.Body.String())
	}
	for _, b := range []string{`{}`, `{"chaos":""}`} {
		if rr := do(s, "POST", "/__admin/chaos", b); rr.Code != 400 {
			t.Fatalf("%s: %d", b, rr.Code)
		}
	}
}

// A chaos answer is a failed call: the stub's webhook must not fire, and the
// journal names the rule.
func TestChaosSkipsWebhooks(t *testing.T) {
	hits := make(chan struct{}, 10)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits <- struct{}{} }))
	defer hook.Close()
	s := stubServer(t, `{"request":{"method":"GET","urlPath":"/w"},
	  "response":{"status":200,"body":"ok","chaos":[{"rate":1,"status":503}]},
	  "serveEventListeners":[{"name":"webhook","parameters":{"method":"POST","url":"`+hook.URL+`"}}]}`)
	do(s, "POST", "/__admin/chaos", `{"chaos":"on"}`)
	if rr := call(s, "GET", "/w", "", nil); rr.Code != 503 {
		t.Fatalf("want chaos 503, got %d", rr.Code)
	}
	select {
	case <-hits:
		t.Fatal("webhook fired on a chaos answer")
	case <-time.After(300 * time.Millisecond):
	}
	if e := s.Journal.List("", 1)[0]; !e.Chaos || strings.Contains(e.Detail, "webhook") {
		t.Fatalf("journal: %+v", e)
	}
}
