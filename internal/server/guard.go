package server

import (
	"github.com/tggo/mockapot/internal/journal"
	"net/http"
	"net/url"
	"strings"
)

// crossSite reports a browser request to the admin API that another site
// made (CSRF): a page on evil.example doing fetch(".../__admin/mappings",
// {mode: "no-cors", method: "POST"}). Browsers always send Sec-Fetch-Site
// and/or Origin on such requests; curl and agents send neither, so they pass.
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none": // none = typed into the address bar
	default: // same-site, cross-site
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	// "null" is a sandboxed document, e.g. a mocked HTML page (see sandbox).
	return err != nil || origin == "null" || !strings.EqualFold(u.Host, r.Host)
}

// sandbox is set on every mocked response. A stub can serve HTML on the
// mock's own origin; without this its scripts would be same-origin with
// /__admin and could read the journal or rewrite stubs. A sandboxed document
// gets an opaque origin, so crossSite rejects its admin calls. Clients that
// are not browsers ignore the header; a stub can override it.
const sandbox = "sandbox"

// redact returns a copy of h with credential values replaced. The auth
// scheme ("Bearer", "Basic") is kept: it is often what a stub matches on.
func redact(h http.Header, keep bool) http.Header {
	out := make(http.Header, len(h))
	for k, vs := range h {
		cp := append([]string(nil), vs...)
		if !keep && journal.SecretHeader(k) {
			for i, v := range cp {
				if scheme, _, ok := strings.Cut(v, " "); ok && (k == "Authorization" || k == "Proxy-Authorization") {
					cp[i] = scheme + " [redacted]"
				} else {
					cp[i] = "[redacted]"
				}
			}
		}
		out[k] = cp
	}
	return out
}
