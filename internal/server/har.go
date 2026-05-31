package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/stub"
)

// HAR 1.2 (http://www.softwareishard.com/blog/har-12-spec/), the format
// Chrome DevTools, Firefox, mitmproxy and Charles save traffic in.
//
//	POST /__admin/import/har[?host=true]   a HAR file → one stub per call
//	GET  /__admin/requests.har             the in-memory journal as HAR
//
// Import makes the same stubs record mode makes (exact URL, request body
// pinned, status, Content-Type, body). The same call twice keeps the last
// answer: a stub for the same request overwrites the earlier file.

type harFile struct {
	Log harLog `json:"log"`
}

type harLog struct {
	Version string     `json:"version"`
	Creator harCreator `json:"creator"`
	Entries []harEntry `json:"entries"`
}

type harCreator struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type harEntry struct {
	StartedDateTime string      `json:"startedDateTime"`
	Time            float64     `json:"time"`
	Request         harRequest  `json:"request"`
	Response        harResponse `json:"response"`
	Cache           struct{}    `json:"cache"`
	Timings         harTimings  `json:"timings"`
	Comment         string      `json:"comment,omitempty"`
}

type harRequest struct {
	Method      string       `json:"method"`
	URL         string       `json:"url"`
	HTTPVersion string       `json:"httpVersion"`
	Cookies     []harNV      `json:"cookies"`
	Headers     []harNV      `json:"headers"`
	QueryString []harNV      `json:"queryString"`
	PostData    *harPostData `json:"postData,omitempty"`
	HeadersSize int          `json:"headersSize"`
	BodySize    int          `json:"bodySize"`
}

type harResponse struct {
	Status      int        `json:"status"`
	StatusText  string     `json:"statusText"`
	HTTPVersion string     `json:"httpVersion"`
	Cookies     []harNV    `json:"cookies"`
	Headers     []harNV    `json:"headers"`
	Content     harContent `json:"content"`
	RedirectURL string     `json:"redirectURL"`
	HeadersSize int        `json:"headersSize"`
	BodySize    int        `json:"bodySize"`
}

type harNV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type harPostData struct {
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
}

type harContent struct {
	Size     int    `json:"size"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text,omitempty"`
	Encoding string `json:"encoding,omitempty"` // "base64" for binary bodies
}

type harTimings struct {
	Send    float64 `json:"send"`
	Wait    float64 `json:"wait"`
	Receive float64 `json:"receive"`
}

// harSkip is a HAR entry that did not become a stub, and why.
type harSkip struct {
	URL string `json:"url"`
	Why string `json:"why"`
}

// importHAR saves one stub per usable entry. With pinHost each stub answers
// only the host it was recorded from (proxy mode, several APIs in one dir).
func (s *Server) importHAR(raw []byte, pinHost bool) (files []string, skipped []harSkip, err error) {
	var h harFile
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, nil, fmt.Errorf("not a HAR file: %w", err)
	}
	if h.Log.Entries == nil {
		return nil, nil, fmt.Errorf("not a HAR file: no log.entries")
	}
	seen := map[string]bool{}
	var mappings []*stub.Mapping
	for _, e := range h.Log.Entries {
		skip := func(why string) { skipped = append(skipped, harSkip{URL: e.Request.URL, Why: why}) }
		u, err := url.Parse(e.Request.URL)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https"):
			skip("not an http(s) URL")
			continue
		case e.Request.Method == http.MethodConnect:
			skip("CONNECT")
			continue
		case e.Response.Status == 0:
			skip("no response (failed, blocked or cancelled)")
			continue
		case e.Response.Status < 100 || e.Response.Status > 999:
			skip("status outside 100..999") // would fail the stub check and break loading the whole dir
			continue
		}
		body := []byte(e.Response.Content.Text)
		if e.Response.Content.Encoding == "base64" {
			if body, err = base64.StdEncoding.DecodeString(e.Response.Content.Text); err != nil {
				skip("response body: bad base64")
				continue
			}
		}
		if len(body) == 0 && e.Response.Content.Size > 0 {
			skip("response body was not saved in the HAR")
			continue
		}
		var reqBody []byte
		if e.Request.PostData != nil {
			reqBody = []byte(e.Request.PostData.Text)
		}
		hdr := http.Header{}
		for _, nv := range e.Response.Headers {
			hdr.Add(nv.Name, nv.Value)
		}
		if hdr.Get("Content-Type") == "" && e.Response.Content.MimeType != "" {
			hdr.Set("Content-Type", e.Response.Content.MimeType)
		}
		m := exchangeStub("har", e.Request.Method, u.RequestURI(), reqBody, e.Response.Status, hdr, body)
		if pinHost {
			m.Request.Host = u.Hostname()
		}
		mappings = append(mappings, m)
	}
	// One write pass and one reload, not a reload per call.
	paths, err := s.Stubs.SaveAll("har", mappings)
	for _, p := range paths {
		if name := baseName(p); !seen[name] {
			seen[name] = true
			files = append(files, name)
		}
	}
	return files, skipped, err
}

func harHeader(h []harNV, name string) string {
	for _, nv := range h {
		if strings.EqualFold(nv.Name, name) {
			return nv.Value
		}
	}
	return ""
}

// exportHAR writes journal entries (oldest first) as a HAR log.
func exportHAR(entries []*journal.Entry) harFile {
	out := harFile{Log: harLog{Version: "1.2", Creator: harCreator{Name: "mockapot", Version: "1"}, Entries: []harEntry{}}}
	for _, e := range entries {
		scheme := e.Proxied
		if scheme == "" {
			scheme = "http"
		}
		full := scheme + "://" + e.Host + e.URI
		he := harEntry{
			StartedDateTime: e.Time.UTC().Format(time.RFC3339Nano),
			Time:            e.DurationMS,
			Timings:         harTimings{Wait: e.DurationMS},
			Request: harRequest{
				Method: e.Method, URL: full, HTTPVersion: "HTTP/1.1",
				Cookies: []harNV{}, Headers: harHeaders(e.ReqHeaders), QueryString: harQuery(e.URI),
				HeadersSize: -1, BodySize: e.ReqSize,
			},
			Response: harResponse{
				Status: e.Status, StatusText: http.StatusText(e.Status), HTTPVersion: "HTTP/1.1",
				Cookies: []harNV{}, Headers: harHeaders(e.RespHeaders),
				Content:     harContent{Size: e.RespSize, MimeType: first(e.RespHeaders, "Content-Type"), Text: e.RespBody, Encoding: e.RespBodyEnc},
				HeadersSize: -1, BodySize: e.RespSize,
			},
			Comment: "mockapot: " + e.Source,
		}
		if e.ReqBody != "" {
			text := e.ReqBody
			if e.ReqBodyEnc == "base64" { // postData has no encoding field: keep it readable as text
				if b, err := base64.StdEncoding.DecodeString(text); err == nil {
					text = string(b)
				}
			}
			he.Request.PostData = &harPostData{MimeType: first(e.ReqHeaders, "Content-Type"), Text: text}
		}
		if e.Truncated {
			he.Comment += "; a body over 64 KB was cut in the journal"
		}
		out.Log.Entries = append(out.Log.Entries, he)
	}
	return out
}

func harHeaders(h map[string][]string) []harNV {
	out := []harNV{}
	for k, vs := range h {
		for _, v := range vs {
			out = append(out, harNV{Name: k, Value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func harQuery(uri string) []harNV {
	out := []harNV{}
	u, err := url.Parse(uri)
	if err != nil {
		return out
	}
	for k, vs := range u.Query() {
		for _, v := range vs {
			out = append(out, harNV{Name: k, Value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func first(h map[string][]string, k string) string {
	if v := http.Header(h).Values(k); len(v) > 0 {
		return v[0]
	}
	return ""
}
