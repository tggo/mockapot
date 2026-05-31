// Package journal keeps a detailed record of every request the mock served:
// the last N in memory (for the dashboard and the admin API) and all of them
// appended to a JSONL file. Subscribers get each entry live (SSE).
package journal

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"time"
	"unicode/utf8"
)

// Entry is one request/response pair.
type Entry struct {
	ID         int64               `json:"id"`
	Time       time.Time           `json:"time"`
	Method     string              `json:"method"`
	URI        string              `json:"uri"`
	Host       string              `json:"host"`
	Proxied    string              `json:"proxied,omitempty"` // proxy mode: "https" or "http", the scheme the client asked for
	Remote     string              `json:"remote"`
	ReqHeaders map[string][]string `json:"reqHeaders"`
	ReqBody    string              `json:"reqBody,omitempty"`
	ReqBodyEnc string              `json:"reqBodyEnc,omitempty"` // "base64" when the body is not text
	ReqSize    int                 `json:"reqSize"`              // full size in bytes, before any cut

	Source  string `json:"source"`            // stub | spec | llm | rec | miss | error
	Mapping string `json:"mapping,omitempty"` // stub file that answered or was created
	Detail  string `json:"detail,omitempty"`  // spec operation, LLM error, ...
	Preset  string `json:"preset,omitempty"`  // the preset whose stub or rule answered

	Status      int                 `json:"status"`
	RespHeaders map[string][]string `json:"respHeaders"`
	RespBody    string              `json:"respBody,omitempty"`
	RespBodyEnc string              `json:"respBodyEnc,omitempty"` // "base64" when the body is not text
	RespSize    int                 `json:"respSize"`
	Truncated   bool                `json:"truncated,omitempty"`
	DurationMS  float64             `json:"durationMs"`
	LLMMS       float64             `json:"llmMs,omitempty"`
	DelayMS     float64             `json:"delayMs,omitempty"` // injected by the stub; part of DurationMS
	Chaos       bool                `json:"chaos,omitempty"`   // a chaos rule answered (see Detail)
	Hints       []Hint              `json:"hints,omitempty"`   // miss only: nearest stubs and why they did not match
}

// Hint is a stub that almost answered a missed request.
type Hint struct {
	Stub     string   `json:"stub"`
	Method   string   `json:"method"`
	Path     string   `json:"path"`
	Distance int      `json:"distance"` // path edit distance + 6 per other mismatch
	Why      []string `json:"why"`
}

// MaxBody caps stored bodies; the client still gets the full body.
const MaxBody = 64 << 10

type Journal struct {
	mu     sync.Mutex
	next   int64
	ring   []*Entry
	size   int
	file   *os.File
	subs   map[chan *Entry]struct{}
	counts map[string]int
}

// New keeps the last size entries and appends every entry to path ("" = no file).
func New(size int, path string) (*Journal, error) {
	j := &Journal{size: size, subs: map[chan *Entry]struct{}{}, counts: map[string]int{}}
	if path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		j.file = f
	}
	return j, nil
}

// Add stores e (assigning its ID) and sends it to subscribers.
func (j *Journal) Add(e *Entry) {
	j.mu.Lock()
	j.next++
	e.ID = j.next
	j.ring = append(j.ring, e)
	if len(j.ring) > j.size {
		j.ring = j.ring[len(j.ring)-j.size:]
	}
	j.counts[e.Source]++
	if j.file != nil {
		b, _ := json.Marshal(e)
		j.file.Write(append(b, '\n'))
	}
	for ch := range j.subs {
		select {
		case ch <- e:
		default: // a slow viewer misses entries rather than blocking the mock
		}
	}
	j.mu.Unlock()
}

// List returns entries newest first, filtered by source ("" = all), at most limit.
func (j *Journal) List(source string, limit int) []*Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []*Entry{}
	for i := len(j.ring) - 1; i >= 0 && len(out) < limit; i-- {
		if source == "" || j.ring[i].Source == source {
			out = append(out, j.ring[i])
		}
	}
	return out
}

// All returns the entries kept in memory, oldest first.
func (j *Journal) All() []*Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]*Entry(nil), j.ring...)
}

// Size is how many entries are kept in memory.
func (j *Journal) Size() int { return j.size }

func (j *Journal) Get(id int64) *Entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, e := range j.ring {
		if e.ID == id {
			return e
		}
	}
	return nil
}

// Count counts a request that is not kept (journal sampling).
func (j *Journal) Count(source string) {
	j.mu.Lock()
	j.counts[source]++
	j.mu.Unlock()
}

// MaxSubscribers caps live dashboard feeds: each one gets every entry.
const MaxSubscribers = 16

// Counts returns requests per source since start (or the last Clear).
func (j *Journal) Counts() map[string]int {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make(map[string]int, len(j.counts))
	for k, v := range j.counts {
		out[k] = v
	}
	return out
}

// Clear empties the in-memory list and counters (the JSONL file is kept).
func (j *Journal) Clear() {
	j.mu.Lock()
	j.ring, j.counts = nil, map[string]int{}
	j.mu.Unlock()
}

// Subscribe returns a feed of new entries, or nil when MaxSubscribers are
// already open.
func (j *Journal) Subscribe() chan *Entry {
	ch := make(chan *Entry, 64)
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.subs) >= MaxSubscribers {
		return nil
	}
	j.subs[ch] = struct{}{}
	return ch
}

func (j *Journal) Unsubscribe(ch chan *Entry) {
	j.mu.Lock()
	delete(j.subs, ch)
	j.mu.Unlock()
}

// Body turns raw bytes into what the journal stores: text as is, anything
// else (invalid UTF-8, NUL or other control bytes) as base64 with enc "base64".
// Bodies over MaxBody are cut first.
func Body(b []byte) (text, enc string) {
	if len(b) > MaxBody {
		b = b[:MaxBody]
	}
	if IsText(b) {
		return string(b), ""
	}
	return base64.StdEncoding.EncodeToString(b), "base64"
}

// IsText reports whether b is valid UTF-8 with no control bytes other than
// tab, newline and carriage return. A cut in the middle of a multi-byte rune
// at the very end still counts as text.
func IsText(b []byte) bool {
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			return len(b) < utf8.UTFMax && !utf8.FullRune(b)
		}
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0x7f {
			return false
		}
		b = b[n:]
	}
	return true
}

// secretHeaders hold credentials. The journal, requests.jsonl, the dashboard
// and agents reading /__admin/requests see them redacted unless mockapot runs
// with -log-secrets.
var secretHeaders = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true, "Cookie": true, "Set-Cookie": true,
	"X-Api-Key": true, "X-Auth-Token": true, "X-Goog-Api-Key": true, "Private-Token": true,
}

// SecretHeader reports whether the header named k carries a credential.
func SecretHeader(k string) bool { return secretHeaders[http.CanonicalHeaderKey(k)] }
