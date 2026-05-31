package stub

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Delays and faults, the WireMock fields:
//
//	"fixedDelayMilliseconds": 1500
//	"delayDistribution": {"type": "uniform", "lower": 200, "upper": 900}   (added to the fixed delay)
//	"delayDistribution": {"type": "lognormal", "median": 80, "sigma": 0.6, "maxValue": 5000}
//
// lognormal is how real APIs behave: most answers near the median, a long
// tail (sigma 0.5 puts p99 at ~3.2× the median, sigma 1 at ~10×). maxValue,
// optional, caps a single draw.
//
// Every delay is then scaled by the store's latency factor (-latency):
// 0 = off (dev and unit tests), 1 = as written, 3 = a vendor three times slower.
//	"fault": "CONNECTION_RESET_BY_PEER" | "EMPTY_RESPONSE" | "MALFORMED_RESPONSE_CHUNK" | "RANDOM_DATA_THEN_CLOSE"
//
// A delay ends early when the client gives up (its context is done), so a
// cancelled request does not hold a goroutine for the whole delay.

type Delay struct {
	Type     string  `json:"type"` // uniform | lognormal
	Lower    int     `json:"lower,omitempty"`
	Upper    int     `json:"upper,omitempty"`
	Median   float64 `json:"median,omitempty"`   // lognormal, ms
	Sigma    float64 `json:"sigma,omitempty"`    // lognormal
	MaxValue float64 `json:"maxValue,omitempty"` // lognormal cap, ms; 0 = none
}

var faults = map[string]bool{
	"CONNECTION_RESET_BY_PEER": true, "EMPTY_RESPONSE": true,
	"MALFORMED_RESPONSE_CHUNK": true, "RANDOM_DATA_THEN_CLOSE": true,
}

// ErrFault marks a response that was a simulated failure, not a write error.
var ErrFault = errors.New("simulated fault")

func (r Response) checkTiming() error {
	if r.FixedDelayMilliseconds < 0 {
		return fmt.Errorf("fixedDelayMilliseconds must be >= 0")
	}
	if d := r.DelayDistribution; d != nil {
		switch {
		case d.Type == "uniform" && d.Lower >= 0 && d.Upper >= d.Lower:
		case d.Type == "lognormal" && d.Median > 0 && d.Sigma >= 0 && d.Sigma <= 4 && d.MaxValue >= 0:
		default:
			return fmt.Errorf(`delayDistribution: want {"type":"uniform","lower":N,"upper":M} with 0 <= N <= M, or {"type":"lognormal","median":ms,"sigma":S} with median > 0, 0 <= sigma <= 4 and optional maxValue`)
		}
	}
	if r.Fault != "" && !faults[r.Fault] {
		return fmt.Errorf("fault %q: want CONNECTION_RESET_BY_PEER, EMPTY_RESPONSE, MALFORMED_RESPONSE_CHUNK or RANDOM_DATA_THEN_CLOSE", r.Fault)
	}
	return nil
}

// delay draws the mapping's delay once, before the latency factor.
func (r Response) delay() time.Duration {
	ms := float64(r.FixedDelayMilliseconds)
	if d := r.DelayDistribution; d != nil {
		switch {
		case d.Type == "lognormal":
			ms += d.draw()
		case d.Upper > d.Lower:
			n, _ := rand.Int(rand.Reader, big.NewInt(int64(d.Upper-d.Lower+1)))
			ms += float64(d.Lower) + float64(n.Int64())
		default:
			ms += float64(d.Lower)
		}
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// draw is one lognormal sample: median * e^(sigma * Z), Z standard normal.
func (d *Delay) draw() float64 {
	v := d.Median * math.Exp(d.Sigma*mrand.NormFloat64())
	if d.MaxValue > 0 && v > d.MaxValue {
		v = d.MaxValue
	}
	return v
}

// ParseLatency reads -latency: "off" (no delays), "real" (as written) or
// "x<N>" (every delay times N, N > 0, decimals allowed).
func ParseLatency(s string) (float64, error) {
	switch s {
	case "off":
		return 0, nil
	case "real", "":
		return 1, nil
	}
	if f, err := strconv.ParseFloat(strings.TrimPrefix(s, "x"), 64); err == nil && strings.HasPrefix(s, "x") && f > 0 && f <= 1000 {
		return f, nil
	}
	return 0, fmt.Errorf(`latency %q: want off, real or x<N> (for example x3)`, s)
}

// LatencyName is the inverse of ParseLatency.
func LatencyName(f float64) string {
	switch f {
	case 0:
		return "off"
	case 1:
		return "real"
	}
	return "x" + strconv.FormatFloat(f, 'f', -1, 64)
}

// wait sleeps for the mapping's delay or until ctx is done.
func wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fault breaks the connection the way the mapping asks.
func fault(w http.ResponseWriter, kind string) error {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return fmt.Errorf("fault %s: connection cannot be taken over (HTTP/2?)", kind)
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return fmt.Errorf("fault %s: %w", kind, err)
	}
	defer conn.Close()
	switch kind {
	case "CONNECTION_RESET_BY_PEER":
		if tc, ok := conn.(*net.TCPConn); ok {
			tc.SetLinger(0) // close sends RST instead of FIN
		}
	case "EMPTY_RESPONSE":
		// close without a byte
	case "MALFORMED_RESPONSE_CHUNK":
		writeRaw(buf, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: application/json\r\n\r\n5\r\n{\"ok\"\r\nzz\r\n")
	case "RANDOM_DATA_THEN_CLOSE":
		junk := make([]byte, 256)
		rand.Read(junk)
		buf.Write(junk)
		buf.Flush()
	}
	return fmt.Errorf("%w: %s", ErrFault, kind)
}

func writeRaw(buf *bufio.ReadWriter, s string) {
	buf.WriteString(s)
	buf.Flush()
}
