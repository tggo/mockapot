// Package jsonpath evaluates the plain subset of JSONPath that mocks need:
// $.a.b, $['a b'], $.list[0], $.list[-1], $.list[*].name and $..name (deep scan).
// Filters and slices are not supported.
package jsonpath

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type step struct {
	key   string // object key ("" with index or wild)
	index *int   // array index, may be negative
	wild  bool   // [*] or .*
	deep  bool   // ..key
}

// Parse splits a path into steps.
func parse(path string) ([]step, error) {
	p := strings.TrimSpace(path)
	if !strings.HasPrefix(p, "$") {
		return nil, fmt.Errorf("jsonpath %q must start with $", path)
	}
	p = p[1:]
	var out []step
	for p != "" {
		switch {
		case strings.HasPrefix(p, ".."):
			p = p[2:]
			k, rest := ident(p)
			if k == "" {
				return nil, fmt.Errorf("jsonpath %q: key after ..", path)
			}
			out, p = append(out, step{key: k, deep: true}), rest
		case strings.HasPrefix(p, "."):
			p = p[1:]
			if strings.HasPrefix(p, "*") {
				out, p = append(out, step{wild: true}), p[1:]
				continue
			}
			k, rest := ident(p)
			if k == "" {
				return nil, fmt.Errorf("jsonpath %q: empty key", path)
			}
			out, p = append(out, step{key: k}), rest
		case strings.HasPrefix(p, "["):
			end := strings.IndexByte(p, ']')
			if end < 0 {
				return nil, fmt.Errorf("jsonpath %q: missing ]", path)
			}
			in := strings.TrimSpace(p[1:end])
			p = p[end+1:]
			switch {
			case in == "*":
				out = append(out, step{wild: true})
			case len(in) >= 2 && (in[0] == '\'' || in[0] == '"') && in[len(in)-1] == in[0]:
				out = append(out, step{key: in[1 : len(in)-1]})
			default:
				n, err := strconv.Atoi(in)
				if err != nil {
					return nil, fmt.Errorf("jsonpath %q: unsupported [%s] (no filters or slices)", path, in)
				}
				out = append(out, step{index: &n})
			}
		default:
			return nil, fmt.Errorf("jsonpath %q: unexpected %q", path, p)
		}
	}
	return out, nil
}

func ident(p string) (string, string) {
	i := strings.IndexAny(p, ".[")
	if i < 0 {
		return p, ""
	}
	return p[:i], p[i:]
}

// Valid reports whether path is in the supported subset.
func Valid(path string) error { _, err := parse(path); return err }

// Find returns every value the path selects in doc (a decoded JSON value).
// A path that selects nothing returns an empty slice.
func Find(doc any, path string) ([]any, error) {
	steps, err := parse(path)
	if err != nil {
		return nil, err
	}
	cur := []any{doc}
	for _, s := range steps {
		var next []any
		for _, v := range cur {
			next = append(next, apply(s, v)...)
		}
		cur = next
	}
	return cur, nil
}

func apply(s step, v any) []any {
	switch {
	case s.deep:
		var out []any
		walk(v, func(x any) {
			if m, ok := x.(map[string]any); ok {
				if c, ok := m[s.key]; ok {
					out = append(out, c)
				}
			}
		})
		return out
	case s.wild:
		switch t := v.(type) {
		case []any:
			return t
		case map[string]any:
			out := make([]any, 0, len(t))
			for _, c := range t {
				out = append(out, c)
			}
			return out
		}
	case s.index != nil:
		if a, ok := v.([]any); ok {
			i := *s.index
			if i < 0 {
				i += len(a)
			}
			if i >= 0 && i < len(a) {
				return []any{a[i]}
			}
		}
	default:
		if m, ok := v.(map[string]any); ok {
			if c, ok := m[s.key]; ok {
				return []any{c}
			}
		}
	}
	return nil
}

func walk(v any, f func(any)) {
	f(v)
	switch t := v.(type) {
	case map[string]any:
		for _, c := range t {
			walk(c, f)
		}
	case []any:
		for _, c := range t {
			walk(c, f)
		}
	}
}

// String renders a selected value the way a template or matcher compares it:
// strings as is, null as "", everything else as compact JSON.
func String(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Decode parses a JSON body; ok=false when it is not JSON.
func Decode(body []byte) (any, bool) {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return nil, false
	}
	return v, true
}
