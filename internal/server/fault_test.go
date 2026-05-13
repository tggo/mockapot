package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDelayAndFaults(t *testing.T) {
	s := setup(t)
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/slow"},"response":{"body":"late","fixedDelayMilliseconds":300}}`)
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/jitter"},"response":{"body":"j","delayDistribution":{"type":"uniform","lower":100,"upper":150}}}`)
	for _, f := range []string{"CONNECTION_RESET_BY_PEER", "EMPTY_RESPONSE", "MALFORMED_RESPONSE_CHUNK", "RANDOM_DATA_THEN_CLOSE"} {
		addStub(t, s, `{"request":{"method":"GET","urlPath":"/f/`+f+`"},"response":{"fault":"`+f+`"}}`)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	t0 := time.Now()
	r, err := c.Get(srv.URL + "/slow")
	must(t, err)
	b, _ := io.ReadAll(r.Body)
	if string(b) != "late" || time.Since(t0) < 300*time.Millisecond {
		t.Fatalf("fixed delay: %q after %s", b, time.Since(t0))
	}
	t0 = time.Now()
	c.Get(srv.URL + "/jitter")
	if d := time.Since(t0); d < 100*time.Millisecond || d > 600*time.Millisecond {
		t.Fatalf("uniform delay out of range: %s", d)
	}

	// A client with a 100 ms timeout gives up; the mock must not hold it for 300 ms.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/slow", nil)
	if _, err := c.Do(req); err == nil {
		t.Fatal("timeout client got an answer")
	}

	for _, f := range []string{"CONNECTION_RESET_BY_PEER", "EMPTY_RESPONSE", "MALFORMED_RESPONSE_CHUNK", "RANDOM_DATA_THEN_CLOSE"} {
		r, err := c.Get(srv.URL + "/f/" + f)
		if err == nil {
			_, err = io.ReadAll(r.Body)
		}
		if err == nil {
			t.Errorf("%s: client saw no error", f)
		} else {
			t.Logf("%s → %v", f, err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	for _, e := range s.Journal.List("stub", 100) {
		if strings.HasPrefix(e.URI, "/f/") && (e.Status != 0 || !strings.Contains(e.Detail, "simulated fault")) {
			t.Errorf("journal for %s: status %d detail %q", e.URI, e.Status, e.Detail)
		}
	}
	if w := do(s, "POST", "/__admin/mappings", `{"request":{"method":"GET"},"response":{"fault":"EXPLODE"}}`); w.Code != 400 {
		t.Errorf("unknown fault accepted: %d", w.Code)
	}
}
