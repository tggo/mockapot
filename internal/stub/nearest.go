package stub

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/tggo/mockapot/internal/journal"
)

// Nearest returns up to n stubs closest to a request none of them matched,
// each with every reason it did not match. Closeness = edit distance between
// the request path and the stub's path, plus a fixed cost per other mismatch
// (method, header, query, body), so a stub that differs only in "/api/v3"
// ranks above one for another method on the same path only when that is
// really closer.
func (s *Store) Nearest(r *http.Request, body []byte, n int) []journal.Hint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []journal.Hint
	for _, m := range s.all {
		why, pathDist := reasons(m.Request, r, body)
		if len(why) == 0 {
			continue // it matches; not a miss hint
		}
		other := len(why)
		if pathDist > 0 {
			other-- // the path reason is counted by its distance
		}
		out = append(out, journal.Hint{
			Stub: baseNameOf(m.file), Method: methodOf(m.Request), Path: pathOf(m.Request),
			Distance: pathDist + 6*other, Why: why,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Distance < out[j].Distance })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// reasons lists every part of q that r fails, and the path edit distance
// (0 when the path part matches).
func reasons(q Request, r *http.Request, body []byte) ([]string, int) {
	var why []string
	dist := 0
	if q.Method != "" && q.Method != "ANY" && !strings.EqualFold(q.Method, r.Method) {
		why = append(why, fmt.Sprintf("method: want %s, got %s", strings.ToUpper(q.Method), r.Method))
	}
	if q.Host != "" && !strings.EqualFold(q.Host, hostOf(r)) {
		why = append(why, fmt.Sprintf("host: want %s, got %s", q.Host, hostOf(r)))
	}
	full := r.URL.RequestURI()
	switch {
	case q.URL != "" && q.URL != full:
		dist = max(1, levenshtein(full, q.URL))
		why = append(why, fmt.Sprintf("url: want %s, got %s", q.URL, full))
	case q.URLPath != "" && q.URLPath != r.URL.Path:
		dist = max(1, levenshtein(r.URL.Path, q.URLPath))
		why = append(why, fmt.Sprintf("path: want %s, got %s", q.URLPath, r.URL.Path))
	case q.URLPattern != "" && !(Matcher{Matches: &q.URLPattern}).ok(full):
		dist = max(1, levenshtein(full, q.URLPattern))
		why = append(why, fmt.Sprintf("url does not match pattern %s", q.URLPattern))
	case q.URLPathPattern != "" && !(Matcher{Matches: &q.URLPathPattern}).ok(r.URL.Path):
		dist = max(1, levenshtein(r.URL.Path, q.URLPathPattern))
		why = append(why, fmt.Sprintf("path does not match pattern %s", q.URLPathPattern))
	}
	for _, k := range sortedKeys(q.Headers) {
		m := q.Headers[k]
		_, present := r.Header[http.CanonicalHeaderKey(k)]
		if v := r.Header.Get(k); !m.okValue(v, present) {
			if m.Absent != nil && *m.Absent {
				why = append(why, "header "+k+": want absent, is present")
			} else if !present {
				why = append(why, "header "+k+": missing")
			} else if journal.SecretHeader(k) {
				why = append(why, "header "+k+": value does not match (credential, not shown)")
			} else {
				why = append(why, "header "+k+": "+m.describe()+", got "+clipStr(v))
			}
		}
	}
	for _, k := range sortedKeys(q.QueryParameters) {
		m := q.QueryParameters[k]
		present := r.URL.Query().Has(k)
		if v := r.URL.Query().Get(k); m.okValue(v, present) {
			continue
		} else if m.Absent != nil && *m.Absent {
			why = append(why, "query "+k+": want absent, is present")
		} else if !present {
			why = append(why, "query "+k+": missing")
		} else {
			why = append(why, "query "+k+": "+m.describe()+", got "+clipStr(v))
		}
	}
	for i, p := range q.BodyPatterns {
		if !p.ok(body) {
			why = append(why, fmt.Sprintf("body pattern %d: %s", i+1, p.describe(body)))
		}
	}
	return why, dist
}

func (m Matcher) describe() string {
	switch {
	case m.EqualTo != nil:
		return "want equalTo " + clipStr(*m.EqualTo)
	case m.Contains != nil:
		return "want contains " + clipStr(*m.Contains)
	case m.Matches != nil:
		return "want matches " + clipStr(*m.Matches)
	case m.DoesNotMatch != nil:
		return "want doesNotMatch " + clipStr(*m.DoesNotMatch)
	case m.Absent != nil && *m.Absent:
		return "want absent"
	case m.Absent != nil:
		return "want present"
	}
	return "any"
}

func (p BodyPattern) describe(body []byte) string {
	switch {
	case p.GraphqlOperation != nil:
		got := graphqlOperation(body)
		if got == "" {
			got = "none"
		}
		return "want graphqlOperation " + *p.GraphqlOperation + ", got " + got
	case len(p.EqualToJSON) > 0:
		return "want equalToJson " + clipStr(string(p.EqualToJSON))
	case len(p.MatchesJSONPath) > 0:
		return "want matchesJsonPath " + clipStr(string(p.MatchesJSONPath))
	case p.EqualToXML != nil:
		return "want equalToXml " + clipStr(*p.EqualToXML)
	case len(p.MatchesXPath) > 0:
		return "want matchesXPath " + clipStr(string(p.MatchesXPath))
	}
	return Matcher{EqualTo: p.EqualTo, Contains: p.Contains, Matches: p.Matches, DoesNotMatch: p.DoesNotMatch}.describe() + " on the raw body"
}

func methodOf(q Request) string {
	if q.Method == "" {
		return "ANY"
	}
	return strings.ToUpper(q.Method)
}

func pathOf(q Request) string {
	for _, p := range []string{q.URL, q.URLPath, q.URLPattern, q.URLPathPattern} {
		if p != "" {
			return p
		}
	}
	return "(any path)"
}

func baseNameOf(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func sortedKeys(m map[string]Matcher) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func clipStr(s string) string {
	if len(s) > 80 {
		return s[:77] + "..."
	}
	return s
}

// levenshtein counts single-byte edits between a and b.
func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
