package stub

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"time"
)

// Delays and faults, the WireMock fields:
//
//	"fixedDelayMilliseconds": 1500
//	"delayDistribution": {"type": "uniform", "lower": 200, "upper": 900}   (added to the fixed delay)
//	"fault": "CONNECTION_RESET_BY_PEER" | "EMPTY_RESPONSE" | "MALFORMED_RESPONSE_CHUNK" | "RANDOM_DATA_THEN_CLOSE"
//
// A delay ends early when the client gives up (its context is done), so a
// cancelled request does not hold a goroutine for the whole delay.

type Delay struct {
	Type  string `json:"type"` // only "uniform"
	Lower int    `json:"lower"`
	Upper int    `json:"upper"`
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
		if d.Type != "uniform" || d.Lower < 0 || d.Upper < d.Lower {
			return fmt.Errorf(`delayDistribution: want {"type":"uniform","lower":N,"upper":M} with 0 <= N <= M`)
		}
	}
	if r.Fault != "" && !faults[r.Fault] {
		return fmt.Errorf("fault %q: want CONNECTION_RESET_BY_PEER, EMPTY_RESPONSE, MALFORMED_RESPONSE_CHUNK or RANDOM_DATA_THEN_CLOSE", r.Fault)
	}
	return nil
}

func (r Response) delay() time.Duration {
	ms := r.FixedDelayMilliseconds
	if d := r.DelayDistribution; d != nil && d.Upper > d.Lower {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(d.Upper-d.Lower+1)))
		ms += d.Lower + int(n.Int64())
	} else if d != nil {
		ms += d.Lower
	}
	return time.Duration(ms) * time.Millisecond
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
