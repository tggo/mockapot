package server

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// FuzzRefMatch: ref_name patterns (GitHub rulesets) never panic, a branch
// matches its own name and ~ALL, and ** crosses slashes.
func FuzzRefMatch(f *testing.F) {
	for _, s := range []string{
		"~ALL", "~DEFAULT_BRANCH", "refs/heads/main", "refs/heads/release/*", "refs/heads/release/**", "refs/heads/**",
		"refs/heads/feature/**/x", "**", "*", "[", "refs/heads/[a-", "refs/heads/\\", "", "refs/tags/v*",
	} {
		f.Add(s, "main", "main")
		f.Add(s, "release/1.0", "main")
		f.Add(s, "feature/a/b/x", "develop")
	}
	f.Fuzz(func(t *testing.T, pattern, branch, def string) {
		refMatch([]string{pattern}, branch, def)
		if !refMatch([]string{"~ALL"}, branch, def) {
			t.Fatal("~ALL must match every branch")
		}
		if !refMatch([]string{"~DEFAULT_BRANCH"}, def, def) {
			t.Fatal("~DEFAULT_BRANCH must match the default branch")
		}
		if !refMatch([]string{"refs/heads/" + branch}, branch, def) {
			t.Fatalf("refs/heads/%s must match branch %q", branch, branch)
		}
		if !refMatch([]string{"refs/heads/**"}, branch, def) {
			t.Fatalf("refs/heads/** must match branch %q", branch)
		}
		if !refMatch([]string{"refs/heads/dir/**"}, "dir/"+branch, def) {
			t.Fatalf("refs/heads/dir/** must match branch dir/%s", branch)
		}
	})
}

// FuzzLabelNames: labels come out trimmed, non-empty and without repeats,
// from any body shape.
func FuzzLabelNames(f *testing.F) {
	for _, s := range []string{
		`{"labels":["bug","bug"," docs "]}`, `{"labels":"bug"}`, `["a","b"]`, `{"labels":[{"name":"x"},{"name":""},3,null]}`,
		`{}`, `[]`, `null`, `{"labels":{"name":"x"}}`, `7`, `{"labels":[[]]}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		var in map[string]any
		_ = json.Unmarshal([]byte(raw), &in)
		out := labelNames(in, []byte(raw))
		if out == nil {
			t.Fatal("labelNames returns an empty list, not nil (it is marshalled as [])")
		}
		seen := map[string]bool{}
		for _, n := range out {
			if n == "" || n != strings.TrimSpace(n) || seen[n] {
				t.Fatalf("labelNames(%q) = %q: empty, untrimmed or repeated name", raw, out)
			}
			seen[n] = true
		}
	})
}

// FuzzIDs: a JSON id prints as the number it holds (no exponent, no
// overflow), and idList keeps one entry per element.
func FuzzIDs(f *testing.F) {
	for _, s := range []string{
		`[123456789, "42", 7]`, `[1.5]`, `[1e20]`, `[-1e30]`, `[9007199254740993]`, `[-0]`, `[null, true, {}, []]`,
		`"x"`, `[]`, `[1e308]`, `[18446744073709551615]`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		var v any
		if json.Unmarshal([]byte(raw), &v) != nil {
			return
		}
		list := idList(v)
		if arr, ok := v.([]any); ok && len(list) != len(arr) {
			t.Fatalf("idList(%s) has %d entries for %d elements", raw, len(list), len(arr))
		}
		for _, x := range []any{v} {
			if n, ok := x.(float64); ok && n == math.Trunc(n) {
				s := idStr(n)
				back, err := strconv.ParseFloat(s, 64)
				if err != nil || back != n {
					t.Fatalf("idStr(%v) = %q, which is %v", n, s, back)
				}
				if strings.ContainsAny(s, "eE.") {
					t.Fatalf("idStr(%v) = %q: want plain digits", n, s)
				}
			}
		}
		if arr, ok := v.([]any); ok {
			for i, x := range arr {
				if n, ok := x.(float64); ok && n == math.Trunc(n) {
					if got := idStr(n); list[i] != got {
						t.Fatalf("idList[%d] = %q, idStr = %q", i, list[i], got)
					}
					back, err := strconv.ParseFloat(list[i], 64)
					if err != nil || back != n {
						t.Fatalf("idStr(%v) = %q, which is %v", n, list[i], back)
					}
				}
			}
		}
	})
}

// FuzzImportHAR: any bytes given to the HAR import either fail with "not a
// HAR file" or import, never panic; whatever it saves loads again and can be
// served (a status the HTTP server refuses would panic the connection).
func FuzzImportHAR(f *testing.F) {
	for _, name := range []string{"chrome.har", "mitmproxy.har"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw, false)
		f.Add(raw, true)
	}
	f.Add([]byte(`{"log":{"entries":[]}}`), false)
	f.Add([]byte(`{"log":{"entries":[{"request":{"method":"GET","url":"http://a/b?c=d"},"response":{"status":200,"content":{"mimeType":"application/json","text":"{\"a\":1}"}}}]}}`), false)
	f.Add([]byte(`{"log":{"entries":[{"request":{"method":"POST","url":"https://a/b","postData":{"text":"x=1"}},"response":{"status":1000,"headers":[{"name":"X","value":"y"}],"content":{"encoding":"base64","text":"aGk="}}}]}}`), true)
	f.Add([]byte(`{"log":{"entries":[{"request":{"method":"GET","url":"http://a/"},"response":{"status":-3,"content":{"size":5}}}]}}`), false)
	f.Fuzz(func(t *testing.T, raw []byte, pinHost bool) {
		s := emptyServer(t)
		_, _, err := s.importHAR(raw, pinHost)
		if err != nil {
			if !strings.Contains(err.Error(), "not a HAR file") {
				t.Fatalf("import failed after the file parsed: %v", err)
			}
			return
		}
		if err := s.Stubs.Reload(); err != nil {
			t.Fatalf("imported stubs do not load: %v", err)
		}
		var h harFile
		if json.Unmarshal(raw, &h) != nil {
			return
		}
		for _, e := range h.Log.Entries {
			u, err := url.Parse(e.Request.URL)
			if err != nil || e.Request.Method == "" || strings.ContainsAny(e.Request.Method, " \r\n\x00") || u.Host == "" {
				continue
			}
			body := ""
			if e.Request.PostData != nil {
				body = e.Request.PostData.Text
			}
			r := &http.Request{Method: e.Request.Method, URL: u, Host: u.Host, Header: http.Header{}}
			if m := s.Stubs.Find(r, []byte(body)); m != nil {
				s.Stubs.Write(httptest.NewRecorder(), r, []byte(body), m)
			}
		}
	})
}
