package server

import (
	"strings"
	"testing"
	"time"
)

func timed(s *Server, path string) (time.Duration, int) {
	start := time.Now()
	c := call(s, "GET", path, "", nil).Code
	return time.Since(start), c
}

func TestLatencyModes(t *testing.T) {
	s := stubServer(t,
		`{"request":{"urlPath":"/slow"},"response":{"status":200,"fixedDelayMilliseconds":2000}}`,
		`{"request":{"urlPath":"/d100"},"response":{"status":200,"fixedDelayMilliseconds":100}}`)
	s.Stubs.SetLatency(0)
	if d, c := timed(s, "/slow"); c != 200 || d > 50*time.Millisecond {
		t.Fatalf("off: %v %d", d, c)
	}
	if rr := do(s, "POST", "/__admin/latency", `{"latency":"x3"}`); rr.Code != 200 {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if d, _ := timed(s, "/d100"); d < 290*time.Millisecond || d > 400*time.Millisecond {
		t.Fatalf("x3 of 100 ms: %v", d)
	}
	e := s.Journal.List("", 1)[0]
	if e.DelayMS < 299 || e.DelayMS > 301 {
		t.Fatalf("journal delayMs %v", e.DelayMS)
	}
	st := do(s, "GET", "/__admin/status", "").Body.String()
	if !strings.Contains(st, `"latency": "x3"`) || !strings.Contains(st, "· latency x3") {
		t.Fatalf("status: %s", st)
	}
	for _, bad := range []string{`{"latency":"x0"}`, `{"latency":"fast"}`, `{"latency":"3"}`, `nope`} {
		if rr := do(s, "POST", "/__admin/latency", bad); rr.Code != 400 {
			t.Errorf("%s: %d", bad, rr.Code)
		}
	}
	do(s, "POST", "/__admin/latency", `{"latency":"real"}`)
	if d, _ := timed(s, "/d100"); d < 95*time.Millisecond || d > 200*time.Millisecond {
		t.Fatalf("real: %v", d)
	}
}

func TestLognormalValidated(t *testing.T) {
	s := stubServer(t)
	for _, m := range []string{
		`{"request":{"urlPath":"/a"},"response":{"status":200,"delayDistribution":{"type":"lognormal","sigma":0.5}}}`,
		`{"request":{"urlPath":"/a"},"response":{"status":200,"delayDistribution":{"type":"lognormal","median":100,"sigma":-1}}}`,
		`{"request":{"urlPath":"/a"},"response":{"status":200,"delayDistribution":{"type":"gauss","median":100}}}`,
	} {
		if rr := do(s, "POST", "/__admin/mappings", m); rr.Code != 400 {
			t.Errorf("%s: %d", m, rr.Code)
		}
	}
	ok := `{"request":{"urlPath":"/a"},"response":{"status":200,"delayDistribution":{"type":"lognormal","median":20,"sigma":0.4,"maxValue":200}}}`
	if rr := do(s, "POST", "/__admin/mappings", ok); rr.Code >= 300 {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
}

func TestLatencyEmptyIs400(t *testing.T) {
	s := stubServer(t)
	for _, b := range []string{`{}`, `{"latency":""}`} {
		if rr := do(s, "POST", "/__admin/latency", b); rr.Code != 400 {
			t.Fatalf("%s: %d", b, rr.Code)
		}
	}
}
