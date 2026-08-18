package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// metrics is a small Prometheus text exporter for GET /__metrics, written by
// hand to keep mockapot free of the client library. Series:
//
//	mockapot_requests_total{source,stub,code}        counter
//	mockapot_request_duration_seconds{source,stub}   histogram (includes injected delay)
//	mockapot_chaos_total{stub}                       counter
//
// stub is the mapping file name, or "" for answers that came from no stub
// (spec, state, miss). Cardinality is bounded by the number of stub files.
type metrics struct {
	mu       sync.Mutex
	requests map[[3]string]uint64
	hist     map[[2]string]*histogram
	chaos    map[string]uint64
}

var buckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type histogram struct {
	counts []uint64 // per bucket, not cumulative
	sum    float64
	n      uint64
}

func (m *metrics) observe(source, stub string, status int, seconds float64, chaos bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.requests == nil {
		m.requests, m.hist, m.chaos = map[[3]string]uint64{}, map[[2]string]*histogram{}, map[string]uint64{}
	}
	code := strconv.Itoa(status)
	if status == 0 {
		code = "fault"
	}
	m.requests[[3]string{source, stub, code}]++
	k := [2]string{source, stub}
	h := m.hist[k]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(buckets))}
		m.hist[k] = h
	}
	for i, b := range buckets {
		if seconds <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += seconds
	h.n++
	if chaos {
		m.chaos[stub]++
	}
}

func (m *metrics) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	// Render under the lock, send without it: a slow scraper must not block
	// observe() for the mock traffic.
	var buf bytes.Buffer
	m.mu.Lock()
	m.writeTo(&buf)
	m.mu.Unlock()
	w.Write(buf.Bytes())
}

func (m *metrics) writeTo(w io.Writer) {
	fmt.Fprintln(w, "# HELP mockapot_requests_total Requests answered, by source, stub file and status code.")
	fmt.Fprintln(w, "# TYPE mockapot_requests_total counter")
	rk := make([][3]string, 0, len(m.requests))
	for k := range m.requests {
		rk = append(rk, k)
	}
	sort.Slice(rk, func(i, j int) bool { return strings.Join(rk[i][:], "\x00") < strings.Join(rk[j][:], "\x00") })
	for _, k := range rk {
		fmt.Fprintf(w, "mockapot_requests_total{source=%q,stub=%q,code=%q} %d\n", k[0], k[1], k[2], m.requests[k])
	}

	fmt.Fprintln(w, "# HELP mockapot_request_duration_seconds Time to answer, including injected delay.")
	fmt.Fprintln(w, "# TYPE mockapot_request_duration_seconds histogram")
	hk := make([][2]string, 0, len(m.hist))
	for k := range m.hist {
		hk = append(hk, k)
	}
	sort.Slice(hk, func(i, j int) bool { return hk[i][0]+"\x00"+hk[i][1] < hk[j][0]+"\x00"+hk[j][1] })
	for _, k := range hk {
		h := m.hist[k]
		var cum uint64
		for i, b := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(w, "mockapot_request_duration_seconds_bucket{source=%q,stub=%q,le=%q} %d\n", k[0], k[1], strconv.FormatFloat(b, 'g', -1, 64), cum)
		}
		fmt.Fprintf(w, "mockapot_request_duration_seconds_bucket{source=%q,stub=%q,le=\"+Inf\"} %d\n", k[0], k[1], h.n)
		fmt.Fprintf(w, "mockapot_request_duration_seconds_sum{source=%q,stub=%q} %g\n", k[0], k[1], h.sum)
		fmt.Fprintf(w, "mockapot_request_duration_seconds_count{source=%q,stub=%q} %d\n", k[0], k[1], h.n)
	}

	fmt.Fprintln(w, "# HELP mockapot_chaos_total Requests answered by a chaos rule instead of the stub.")
	fmt.Fprintln(w, "# TYPE mockapot_chaos_total counter")
	ck := make([]string, 0, len(m.chaos))
	for k := range m.chaos {
		ck = append(ck, k)
	}
	sort.Strings(ck)
	for _, k := range ck {
		fmt.Fprintf(w, "mockapot_chaos_total{stub=%q} %d\n", k, m.chaos[k])
	}
}
