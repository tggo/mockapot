package server

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/stub"
)

// Request verification, as in WireMock: did the service send what it should?
//
//	POST /__admin/requests/count   body: a request pattern → {"count": N, "scanned": M}
//	POST /__admin/requests/find    body: a request pattern → {"requests": [...]}
//	GET  /__admin/requests/unmatched                       → {"requests": [...]}
//
// The pattern is the "request" part of a stub and is checked by the same
// matcher code. Only the in-memory journal is searched (the last
// Journal.Size() entries); bodies over journal.MaxBody were cut when logged,
// and credential headers are redacted unless -log-secrets.

func (s *Server) verifyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /__admin/requests/count", func(w http.ResponseWriter, r *http.Request) {
		found, scanned, ok := s.findRequests(w, r)
		if ok {
			writeJSON(w, 200, map[string]int{"count": len(found), "scanned": scanned})
		}
	})
	mux.HandleFunc("POST /__admin/requests/find", func(w http.ResponseWriter, r *http.Request) {
		found, _, ok := s.findRequests(w, r)
		if ok {
			writeJSON(w, 200, map[string]any{"requests": found})
		}
	})
	mux.HandleFunc("GET /__admin/requests.har", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="mockapot.har"`)
		writeJSON(w, 200, exportHAR(s.Journal.All()))
	})
	mux.HandleFunc("POST /__admin/import/har", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxRequestBody()))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		files, skipped, err := s.importHAR(raw, r.URL.Query().Get("host") == "true")
		if err != nil && files == nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		res := map[string]any{"imported": len(files), "files": files, "skipped": skipped}
		if err != nil {
			res["error"] = err.Error()
		}
		writeJSON(w, 200, res)
	})
	mux.HandleFunc("GET /__admin/requests/unmatched", func(w http.ResponseWriter, r *http.Request) {
		out := []*journal.Entry{}
		for _, e := range s.Journal.All() {
			if e.Source == "miss" {
				out = append(out, e)
			}
		}
		writeJSON(w, 200, map[string]any{"requests": out})
	})
}

// findRequests returns the journal entries (oldest first) matching the
// pattern in r's body, and how many entries were looked at. On a bad pattern
// it writes a 400 and returns ok=false.
func (s *Server) findRequests(w http.ResponseWriter, r *http.Request) ([]*journal.Entry, int, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return nil, 0, false
	}
	if strings.TrimSpace(string(raw)) == "" {
		raw = []byte("{}") // no pattern: every request
	}
	q, err := stub.ParseRequest(raw)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "request pattern: " + err.Error()})
		return nil, 0, false
	}
	all := s.Journal.All()
	found := []*journal.Entry{}
	for _, e := range all {
		req, body := replay(e)
		if req != nil && stub.Match(q, req, body) {
			found = append(found, e)
		}
	}
	return found, len(all), true
}

// replay rebuilds the request of a journal entry for matching.
func replay(e *journal.Entry) (*http.Request, []byte) {
	body := []byte(e.ReqBody)
	if e.ReqBodyEnc == "base64" {
		b, err := base64.StdEncoding.DecodeString(e.ReqBody)
		if err != nil {
			return nil, nil
		}
		body = b
	}
	req, err := http.NewRequest(e.Method, "http://mockapot"+e.URI, nil)
	if err != nil {
		return nil, nil
	}
	req.Host = e.Host
	req.Header = http.Header(e.ReqHeaders).Clone()
	return req, body
}
