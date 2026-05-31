package server

import (
	"net/http"
	"strings"
)

// PresetPort serves one preset on a port of its own (-preset intercom:8081),
// for a service that can change only the host and port of its base URL, not
// the path: http://localhost:8081/contacts answers like
// http://localhost:8080/intercom/contacts. prefix is "/intercom", or "" for
// a preset that answers on the API's own paths (GitHub). Like a request
// through the proxy, a preset port belongs to the vendor: no admin API, no
// dashboard, no probes there.
func (s *Server) PresetPort(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/__") || r.URL.Path == "/llm.md" || r.URL.Path == "/llms.md" || r.Method == http.MethodConnect {
			writeJSON(w, http.StatusNotFound, map[string]string{"mockapot": "this port serves one preset only; the admin API and dashboard are on the main port"})
			return
		}
		if prefix != "" {
			r2 := r.Clone(r.Context())
			r2.URL.Path = prefix + r.URL.Path
			if r.URL.RawPath != "" {
				r2.URL.RawPath = prefix + r.URL.RawPath
			}
			r = r2
		}
		s.ServeHTTP(w, r)
	})
}
