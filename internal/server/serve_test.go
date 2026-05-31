package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tggo/mockapot/internal/journal"
)

func TestServeModeAdminReadOnly(t *testing.T) {
	s := stubServer(t, `{"request":{"urlPath":"/a"},"response":{"status":200,"body":"a"}}`)
	s.Serve = true
	if rr := do(s, "GET", "/__admin/status", ""); rr.Code != 200 || !strings.Contains(rr.Body.String(), "serve (deployed") {
		t.Fatalf("reads must work: %d %s", rr.Code, rr.Body.String())
	}
	m := `{"request":{"urlPath":"/b"},"response":{"status":200}}`
	if rr := do(s, "POST", "/__admin/mappings", m); rr.Code != 403 || !strings.Contains(rr.Body.String(), "-admin-token") {
		t.Fatalf("write without token: %d %s", rr.Code, rr.Body.String())
	}
	s.AdminToken = "t0ken"
	req := httptest.NewRequest("POST", "/__admin/chaos", strings.NewReader(`{"chaos":"on"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != 403 {
		t.Fatalf("wrong token: %d", rr.Code)
	}
	req = httptest.NewRequest("POST", "/__admin/chaos", strings.NewReader(`{"chaos":"on"}`))
	req.Header.Set("Authorization", "Bearer t0ken")
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("right token: %d %s", rr.Code, rr.Body.String())
	}
	if c := call(s, "GET", "/a", "", nil).Code; c != 200 {
		t.Fatalf("stubs must answer: %d", c)
	}
}

// A token also guards a normal (non-serve) instance when it is set.
func TestAdminTokenOutsideServe(t *testing.T) {
	s := stubServer(t)
	s.AdminToken = "x"
	if rr := do(s, "POST", "/__admin/reload", ""); rr.Code != 403 {
		t.Fatalf("%d", rr.Code)
	}
	if rr := do(s, "GET", "/__admin/mappings", ""); rr.Code != 200 {
		t.Fatalf("read: %d", rr.Code)
	}
}

func TestProbes(t *testing.T) {
	s := stubServer(t)
	if rr := do(s, "GET", "/__health", ""); rr.Code != 200 {
		t.Fatal(rr.Code)
	}
	if rr := do(s, "GET", "/__ready", ""); rr.Code != 200 {
		t.Fatalf("ready after Init: %d", rr.Code)
	}
	s.SetReady(false)
	if rr := do(s, "GET", "/__ready", ""); rr.Code != 503 {
		t.Fatalf("shutting down: %d", rr.Code)
	}
	if rr := do(s, "GET", "/__health", ""); rr.Code != 200 {
		t.Fatalf("health stays up while draining: %d", rr.Code)
	}
}

func TestJournalSampling(t *testing.T) {
	s := stubServer(t, `{"request":{"urlPath":"/a"},"response":{"status":200}}`)
	s.SetJournalSample(0)
	for range 50 {
		call(s, "GET", "/a", "", nil)
	}
	if n := len(s.Journal.List("", 100)); n != 0 {
		t.Fatalf("sample 0 kept %d entries", n)
	}
	if c := s.Journal.Counts()["stub"]; c != 50 {
		t.Fatalf("counter must stay exact: %d", c)
	}
	s.SetJournalSample(0.2)
	for range 2000 {
		call(s, "GET", "/a", "", nil)
	}
	if n := len(s.Journal.List("", 1000)); n < 300 || n > 500 {
		t.Fatalf("sample 0.2 of 2000 kept %d", n)
	}
}

func TestMetrics(t *testing.T) {
	s := stubServer(t,
		`{"request":{"urlPath":"/a"},"response":{"status":200}}`,
		`{"request":{"urlPath":"/c"},"response":{"status":200,"chaos":[{"rate":1,"status":503}]}}`)
	s.SetJournalSample(0) // metrics must not depend on the journal
	s.Stubs.SetChaos(1)
	for range 3 {
		call(s, "GET", "/a", "", nil)
	}
	call(s, "GET", "/c", "", nil)
	call(s, "GET", "/missing", "", nil)
	body := do(s, "GET", "/__metrics", "").Body.String()
	for _, want := range []string{
		`mockapot_requests_total{source="stub",stub="a.json",code="200"} 3`,
		`mockapot_requests_total{source="stub",stub="b.json",code="503"} 1`,
		`mockapot_requests_total{source="miss",stub="",code="404"} 1`,
		`mockapot_request_duration_seconds_count{source="stub",stub="a.json"} 3`,
		`mockapot_request_duration_seconds_bucket{source="stub",stub="a.json",le="+Inf"} 3`,
		`mockapot_chaos_total{stub="b.json"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\n%s", want, body)
		}
	}
}

func TestSubscriberCap(t *testing.T) {
	j, _ := journal.New(10, "")
	var chans []chan *journal.Entry
	for range journal.MaxSubscribers {
		chans = append(chans, j.Subscribe())
	}
	if j.Subscribe() != nil {
		t.Fatal("over the cap must be refused")
	}
	j.Unsubscribe(chans[0])
	if j.Subscribe() == nil {
		t.Fatal("a freed slot must be usable")
	}
}

// A bare token without "Bearer " is refused; verification reads need no token.
func TestAdminTokenNeedsBearerAndVerifyIsRead(t *testing.T) {
	s := stubServer(t)
	s.Serve, s.AdminToken = true, "t0ken"
	req := httptest.NewRequest("POST", "/__admin/reload", nil)
	req.Header.Set("Authorization", "t0ken")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != 403 {
		t.Fatalf("bare token: %d", rr.Code)
	}
	s.AdminToken = ""
	if rr := do(s, "POST", "/__admin/requests/count", `{"method":"GET"}`); rr.Code != 200 {
		t.Fatalf("count in serve: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/__admin/requests/find", `{"method":"GET"}`); rr.Code != 200 {
		t.Fatalf("find in serve: %d", rr.Code)
	}
	if st := do(s, "GET", "/__admin/status", "").Body.String(); !strings.Contains(st, `"readOnly": true`) {
		t.Fatalf("status: %s", st)
	}
}

// An open dashboard feed must end when shutdown starts.
func TestEventsEndOnShutdown(t *testing.T) {
	s := stubServer(t)
	ts := httptest.NewServer(s)
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/__admin/events")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { io.Copy(io.Discard, resp.Body); close(done) }()
	s.StartShutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("event stream still open after StartShutdown")
	}
}
