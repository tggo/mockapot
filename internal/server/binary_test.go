package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
)

// pack looks like the start of a git push body: pkt-lines, then PACK with NUL bytes.
var pack = append([]byte("0000PACK\x00\x00\x00\x02\x00\x00\x00\x01"), 0xff, 0x9c, 0x78, 0x01)

func TestBinaryStubAndJournal(t *testing.T) {
	s := setup(t)
	resp := []byte("\x00\x0eunpack ok\n\x00\x01\xff")
	add := `{"request":{"method":"POST","urlPath":"/repo.git/git-receive-pack"},
	  "response":{"status":200,"headers":{"Content-Type":"application/x-git-receive-pack-result"},
	  "base64Body":"` + base64.StdEncoding.EncodeToString(resp) + `"}}`
	if w := do(s, "POST", "/__admin/mappings", add); w.Code != 201 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	w := do(s, "POST", "/repo.git/git-receive-pack", string(pack))
	if !bytes.Equal(w.Body.Bytes(), resp) {
		t.Fatalf("response bytes changed: %q", w.Body.Bytes())
	}

	var e journal.Entry
	must(t, json.Unmarshal(do(s, "GET", "/__admin/requests/1", "").Body.Bytes(), &e))
	if e.ReqBodyEnc != "base64" || e.RespBodyEnc != "base64" {
		t.Fatalf("encodings: req %q resp %q", e.ReqBodyEnc, e.RespBodyEnc)
	}
	if got, _ := base64.StdEncoding.DecodeString(e.ReqBody); !bytes.Equal(got, pack) {
		t.Fatalf("journal request bytes: %q", got)
	}
	if got, _ := base64.StdEncoding.DecodeString(e.RespBody); !bytes.Equal(got, resp) {
		t.Fatalf("journal response bytes: %q", got)
	}
	if e.ReqSize != len(pack) || e.RespSize != len(resp) {
		t.Fatalf("sizes: %d %d", e.ReqSize, e.RespSize)
	}
}

func TestTextBodyStaysText(t *testing.T) {
	s := setup(t)
	do(s, "POST", "/nothing", "привіт\n\tsvit")
	e := s.Journal.List("", 1)[0]
	if e.ReqBodyEnc != "" || e.ReqBody != "привіт\n\tsvit" {
		t.Fatalf("text body: %q %q", e.ReqBodyEnc, e.ReqBody)
	}
}

func TestBinaryBodyFile(t *testing.T) {
	s := setup(t)
	dir := s.Stubs.Dir()
	must(t, os.MkdirAll(filepath.Join(dir, "__files"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "__files", "pack.bin"), pack, 0o644))
	add := `{"request":{"method":"GET","urlPath":"/pack"},"response":{"bodyFileName":"pack.bin"}}`
	if w := do(s, "POST", "/__admin/mappings", add); w.Code != 201 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if w := do(s, "GET", "/pack", ""); !bytes.Equal(w.Body.Bytes(), pack) {
		t.Fatalf("file bytes changed: %q", w.Body.Bytes())
	}
}

func TestBadBase64Rejected(t *testing.T) {
	s := setup(t)
	w := do(s, "POST", "/__admin/mappings", `{"request":{"method":"GET"},"response":{"base64Body":"not base64!"}}`)
	if w.Code != 400 {
		t.Fatalf("bad base64 accepted: %d", w.Code)
	}
}

func TestIsText(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", true},
		{`{"a":1}`, true},
		{"line\r\n\ttab", true},
		{"укр", true},
		{"укр"[:5], true}, // cut mid-rune at the end (MaxBody cut)
		{"a\x00b", false},
		{"\x1b[31m", false},
		{"\xff\xfe", false},
		{"укр"[:1] + "x", false},
	}
	for _, c := range cases {
		if got := journal.IsText([]byte(c.in)); got != c.want {
			t.Errorf("IsText(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestRequestBodyLimit(t *testing.T) {
	s := setup(t)
	s.MaxRequestBody = 1000
	w := do(s, "POST", "/users/1", strings.Repeat("x", 1001))
	if w.Code != 413 {
		t.Fatalf("over limit: %d %s", w.Code, w.Body.String())
	}
	if e := s.Journal.List("", 1)[0]; e.Source != "error" || !strings.Contains(e.Detail, "-max-body") {
		t.Fatalf("journal: %+v", e)
	}
	if w := do(s, "POST", "/nothing", strings.Repeat("x", 1000)); w.Code != 404 {
		t.Fatalf("at the limit must pass: %d", w.Code)
	}
}

type brokenBody struct{ n int }

func (b *brokenBody) Read(p []byte) (int, error) {
	if b.n > 0 {
		b.n = 0
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func TestBrokenUploadIsNotAnswered(t *testing.T) {
	s := setup(t)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/users/1", &brokenBody{n: 1}))
	if w.Code != 400 || strings.Contains(w.Body.String(), "stub user") {
		t.Fatalf("broken upload answered as valid: %d %s", w.Code, w.Body.String())
	}
}
