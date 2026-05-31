package stub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Chaos makes a stub fail at a given rate, for load tests of retries, backoff
// and circuit breakers:
//
//	"chaos": [
//	  {"rate": 0.02,  "status": 429, "headers": {"Retry-After": "2"}, "jsonBody": {"error": "rate limited"}},
//	  {"rate": 0.005, "fault": "CONNECTION_RESET_BY_PEER"},
//	  {"rate": 0.001, "hang": true}
//	]
//
// Rules are tried in order on each request; the rates add up to at most 1 and
// the rest get the normal response. Chaos is off unless mockapot runs with
// -chaos on (or x<N>, every rate times N), so dev runs and unit tests stay
// deterministic. -chaos-seed makes the sequence reproducible.

type ChaosRule struct {
	Rate     float64           `json:"rate"`
	Status   int               `json:"status,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     string            `json:"body,omitempty"`
	JSONBody json.RawMessage   `json:"jsonBody,omitempty"`
	Fault    string            `json:"fault,omitempty"`
	Hang     bool              `json:"hang,omitempty"` // no answer until the client gives up (max maxHang)
}

// maxHang bounds a hang whose client never times out.
const maxHang = 10 * time.Minute

var chaosKeys = map[string]bool{"rate": true, "status": true, "headers": true, "body": true, "jsonBody": true, "fault": true, "hang": true}

func (c *ChaosRule) UnmarshalJSON(b []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	for k := range keys {
		if !chaosKeys[k] {
			return fmt.Errorf("chaos: unknown key %q (supported: rate, status, headers, body, jsonBody, fault, hang)", k)
		}
	}
	type plain ChaosRule
	return json.Unmarshal(b, (*plain)(c))
}

func checkChaos(rules []ChaosRule) error {
	sum := 0.0
	for i, c := range rules {
		if c.Rate <= 0 || c.Rate > 1 {
			return fmt.Errorf("chaos rule %d: rate must be in (0, 1]", i+1)
		}
		sum += c.Rate
		kinds := 0
		if c.Status != 0 {
			kinds++
			if c.Status < 100 || c.Status > 599 {
				return fmt.Errorf("chaos rule %d: status %d", i+1, c.Status)
			}
		}
		if c.Fault != "" {
			kinds++
			if !faults[c.Fault] {
				return fmt.Errorf("chaos rule %d: fault %q: want CONNECTION_RESET_BY_PEER, EMPTY_RESPONSE, MALFORMED_RESPONSE_CHUNK or RANDOM_DATA_THEN_CLOSE", i+1, c.Fault)
			}
		}
		if c.Hang {
			kinds++
		}
		if kinds != 1 {
			return fmt.Errorf("chaos rule %d: want exactly one of status, fault, hang", i+1)
		}
	}
	if sum > 1+1e-9 {
		return fmt.Errorf("chaos: rates add up to %.4g, more than 1", sum)
	}
	return nil
}

// chaosDice is the store's random source for chaos, seedable.
type chaosDice struct {
	mu  sync.Mutex
	rng *mrand.Rand
}

func (d *chaosDice) float() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rng == nil {
		d.rng = mrand.New(mrand.NewPCG(mrand.Uint64(), mrand.Uint64()))
	}
	return d.rng.Float64()
}

func (d *chaosDice) seed(n uint64) {
	d.mu.Lock()
	d.rng = mrand.New(mrand.NewPCG(n, n^0x9e3779b97f4a7c15))
	d.mu.Unlock()
}

// Chaos is the factor every chaos rate is multiplied by: 0 = off (default),
// 1 = as written, 3 = three times more failures.
func (s *Store) Chaos() float64 {
	if p := s.chaos.Load(); p != nil {
		return *p
	}
	return 0
}

func (s *Store) SetChaos(f float64) { s.chaos.Store(&f) }

// SeedChaos makes the following chaos sequence reproducible.
func (s *Store) SeedChaos(n uint64) { s.dice.seed(n) }

// pickChaos returns the rule that fires for this request, or nil.
func (s *Store) pickChaos(m *Mapping) *ChaosRule {
	f := s.Chaos()
	if f == 0 || len(m.Response.Chaos) == 0 {
		return nil
	}
	x, acc := s.dice.float(), 0.0
	for i := range m.Response.Chaos {
		acc += m.Response.Chaos[i].Rate * f
		if x < acc {
			return &m.Response.Chaos[i]
		}
	}
	return nil
}

// write sends the chaos answer. It returns a short label for the journal.
func (c *ChaosRule) write(ctx context.Context, w http.ResponseWriter) (string, error) {
	switch {
	case c.Hang:
		t := time.NewTimer(maxHang)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		return "chaos: hang", ErrFault
	case c.Fault != "":
		return "chaos: " + c.Fault, fault(w, c.Fault)
	}
	for k, v := range c.Headers {
		w.Header().Set(k, v)
	}
	body := []byte(c.Body)
	if len(c.JSONBody) > 0 {
		var buf bytes.Buffer
		if json.Compact(&buf, c.JSONBody) == nil {
			body = buf.Bytes()
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
	}
	w.WriteHeader(c.Status)
	label := "chaos: " + strconv.Itoa(c.Status)
	if len(body) == 0 {
		return label, nil
	}
	_, err := w.Write(body)
	return label, err
}

// ParseChaos reads -chaos: "off" (default), "on" or "x<N>".
func ParseChaos(s string) (float64, error) {
	switch s {
	case "off", "":
		return 0, nil
	case "on":
		return 1, nil
	}
	if f, err := strconv.ParseFloat(strings.TrimPrefix(s, "x"), 64); err == nil && strings.HasPrefix(s, "x") && f > 0 && f <= 1000 {
		return f, nil
	}
	return 0, fmt.Errorf(`chaos %q: want off, on or x<N> (for example x3)`, s)
}

func ChaosName(f float64) string {
	switch f {
	case 0:
		return "off"
	case 1:
		return "on"
	}
	return "x" + strconv.FormatFloat(f, 'f', -1, 64)
}
