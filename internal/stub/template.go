package stub

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tggo/mockapot/internal/jsonpath"
)

// Response templating, a subset of WireMock's Handlebars helpers. It runs only
// for mappings with "transformers": ["response-template"].
//
//	{{request.method}} {{request.url}} {{request.path}}
//	{{request.path.1}}  {{request.path.[1]}}  {{request.pathSegments.[1]}}   (0-based segment)
//	{{request.query.page}}  {{request.headers.X-Request-Id}}  {{request.body}}
//	{{jsonPath request.body '$.name'}}
//	{{sha1 request.body}}  {{sha1 (jsonPath request.body '$.content')}}
//	{{regexExtract request.path 'git/refs/(.+)$'}}   (group 1, or the whole match; "" when none)
//	{{uuid}}  {{now}}  (RFC 3339, UTC)
//
// An expression it does not understand is left in the output unchanged, so a
// typo is visible in the response instead of silently becoming "".

const templateTransformer = "response-template"

type tctx struct {
	r    *http.Request
	body []byte
}

// render replaces every {{ ... }} in s. esc is applied to each inserted value
// (JSON string escaping inside jsonBody, nothing for a plain body).
func (c *tctx) render(s string, esc func(string) string) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	var b strings.Builder
	for {
		i := strings.Index(s, "{{")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		j := strings.Index(s[i:], "}}")
		if j < 0 {
			b.WriteString(s)
			return b.String()
		}
		j += i
		whole := s[i : j+2]
		end := j + 2
		expr := s[i+2 : j]
		// {{{triple}}} is Handlebars' unescaped form; same thing here.
		if strings.HasPrefix(expr, "{") && strings.HasPrefix(s[end:], "}") {
			expr, whole, end = expr[1:], s[i:end+1], end+1
		}
		b.WriteString(s[:i])
		if v, ok := c.eval(strings.TrimSpace(expr)); ok {
			b.WriteString(esc(v))
		} else {
			b.WriteString(whole)
		}
		s = s[end:]
	}
}

// eval evaluates one expression: a helper call or a request value.
func (c *tctx) eval(expr string) (string, bool) {
	args, ok := split(expr)
	if !ok || len(args) == 0 {
		return "", false
	}
	switch args[0] {
	case "uuid":
		return uuid(), len(args) == 1
	case "now":
		return time.Now().UTC().Format(time.RFC3339), len(args) == 1
	case "sha1":
		if len(args) != 2 {
			return "", false
		}
		v, ok := c.arg(args[1])
		sum := sha1.Sum([]byte(v))
		return hex.EncodeToString(sum[:]), ok
	case "regexExtract":
		if len(args) != 3 {
			return "", false
		}
		src, ok := c.arg(args[1])
		expr, eok := unquote(args[2])
		re, err := regexp.Compile(expr)
		if !ok || !eok || err != nil {
			return "", false
		}
		m := re.FindStringSubmatch(src)
		switch {
		case m == nil:
			return "", true
		case len(m) > 1:
			return m[1], true
		}
		return m[0], true
	case "jsonPath":
		if len(args) != 3 {
			return "", false
		}
		src, ok := c.arg(args[1])
		path, pok := unquote(args[2])
		if !ok || !pok {
			return "", false
		}
		doc, dok := jsonpath.Decode([]byte(src))
		if !dok {
			return "", true // not JSON: nothing selected
		}
		vals, err := jsonpath.Find(doc, path)
		if err != nil {
			return "", false
		}
		if len(vals) == 0 {
			return "", true
		}
		if len(vals) == 1 {
			return jsonpath.String(vals[0]), true
		}
		return jsonpath.String(vals), true
	}
	if len(args) == 1 {
		return c.arg(args[0])
	}
	return "", false
}

// arg is a quoted literal, a (sub expression) or a request.* value.
func (c *tctx) arg(a string) (string, bool) {
	if s, ok := unquote(a); ok {
		return s, true
	}
	if strings.HasPrefix(a, "(") && strings.HasSuffix(a, ")") {
		return c.eval(a[1 : len(a)-1])
	}
	return c.request(a)
}

func (c *tctx) request(name string) (string, bool) {
	r := c.r
	parts := strings.Split(name, ".")
	if parts[0] != "request" || len(parts) < 2 {
		return "", false
	}
	key := func(i int) string { // ".[x]" and ".x" both work
		s := strings.Join(parts[i:], ".")
		return strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
	}
	switch parts[1] {
	case "method":
		return r.Method, len(parts) == 2
	case "url":
		return r.URL.RequestURI(), len(parts) == 2
	case "body":
		return string(c.body), len(parts) == 2
	case "host":
		return r.Host, len(parts) == 2
	case "path", "pathSegments":
		if len(parts) == 2 {
			return r.URL.Path, parts[1] == "path"
		}
		n, err := strconv.Atoi(key(2))
		segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if err != nil || n < 0 {
			return "", false
		}
		if n >= len(segs) {
			return "", true
		}
		return segs[n], true
	case "query":
		if len(parts) < 3 {
			return "", false
		}
		return r.URL.Query().Get(key(2)), true
	case "headers":
		if len(parts) < 3 {
			return "", false
		}
		return r.Header.Get(key(2)), true
	}
	return "", false
}

// split cuts an expression into args, keeping 'quoted strings' and (sub exprs) whole.
func split(expr string) ([]string, bool) {
	var out []string
	for i := 0; i < len(expr); {
		switch ch := expr[i]; {
		case ch == ' ' || ch == '\t':
			i++
		case ch == '\'' || ch == '"':
			j := strings.IndexByte(expr[i+1:], ch)
			if j < 0 {
				return nil, false
			}
			out = append(out, expr[i:i+j+2])
			i += j + 2
		case ch == '(':
			depth, j := 0, i
			for ; j < len(expr); j++ {
				if expr[j] == '(' {
					depth++
				} else if expr[j] == ')' {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			if j == len(expr) {
				return nil, false
			}
			out = append(out, expr[i:j+1])
			i = j + 1
		default:
			j := strings.IndexAny(expr[i:], " \t")
			if j < 0 {
				j = len(expr) - i
			}
			out = append(out, expr[i:i+j])
			i += j
		}
	}
	return out, true
}

func unquote(a string) (string, bool) {
	if len(a) >= 2 && (a[0] == '\'' || a[0] == '"') && a[len(a)-1] == a[0] {
		return a[1 : len(a)-1], true
	}
	return "", false
}

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// jsonEscape escapes a value for the inside of a JSON string.
func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

func noEscape(s string) string { return s }

func (m *Mapping) templated() bool {
	for _, t := range m.Response.Transformers {
		if t == templateTransformer {
			return true
		}
	}
	return false
}
