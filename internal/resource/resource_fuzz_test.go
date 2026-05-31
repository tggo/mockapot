package resource

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzPattern: a path template compiles or fails cleanly. For templates whose
// variables are whole path segments, as in /repos/{owner}/{repo}/pulls/{number},
// match(fill(vars)) gives vars back. Other shapes ("/{a}{b}", "/{a}.{b}") split
// ambiguously, so nothing is promised for them.
func FuzzPattern(f *testing.F) {
	for _, s := range []string{
		"/repos/{owner}/{repo}/pulls/{number}", "/repos/{owner}/{repo}/pulls", "/orgs/{org}/teams/{team}/repos/{owner}/{repo}",
		"/a/{x}.json", "/{a}{b}", "/", "", "/{}", "/{1a}", "/a/{x}/", "/a/{x}/b/{x}", "/(a|b)/{x}", "/a+{x}?", "/\\{x}", "/é/{ü}",
	} {
		f.Add(s, "v1", "v2")
	}
	f.Fuzz(func(t *testing.T, tmpl, v1, v2 string) {
		p, err := compile(tmpl)
		if err != nil {
			return
		}
		if !segmentVars(p.tmpl) {
			return // "/{A}{B}": two vars need two runes, "/{A}{A}": "/0000" splits as 0+000; nothing is promised
		}
		vars := map[string]string{}
		for i, name := range p.vars {
			v := []string{v1, v2}[i%2]
			v = strings.NewReplacer("/", "_", "\n", "_").Replace(v)
			if v == "" {
				v = "x"
			}
			vars[name] = v
		}
		path := p.fill(vars)
		got, ok := p.match(path)
		if !ok {
			t.Fatalf("pattern %q: filled path %q does not match (vars %q)", tmpl, path, vars)
		}
		if p.fill(got) != path {
			t.Fatalf("pattern %q: path %q → vars %q → %q", tmpl, path, got, p.fill(got))
		}
		if !reflect.DeepEqual(got, vars) {
			t.Fatalf("pattern %q: vars %q came back as %q from %q", tmpl, vars, got, path)
		}
	})
}

// segmentVars reports whether every {var} of tmpl is a whole path segment.
func segmentVars(tmpl string) bool {
	rest := varRe.ReplaceAllString(tmpl, "")
	if strings.ContainsAny(rest, "{}") {
		return false
	}
	for _, seg := range strings.Split(tmpl, "/") {
		if loc := varRe.FindStringIndex(seg); loc != nil && (loc[0] != 0 || loc[1] != len(seg)) {
			return false
		}
	}
	return true
}

// FuzzRender: templates in a JSON value (defaults, set, respond) never panic;
// text without "{{" is unchanged; modifiers keep valid UTF-8 valid.
func FuzzRender(f *testing.F) {
	for _, s := range []string{
		`"{{seq}}"`, `"{{gid}}"`, `"{{owner}}/{{repo}}"`, `"{{workflow_id|stem|title}}"`, `"{{item.a.b}}"`, `"n={{item.a.n}}"`,
		`{"head":{"ref":"{{head}}","sha":"{{sha}}"},"id":"{{uuid}}","at":"{{now}}"}`, `["{{x|upper}}","{{x|lower}}","{{x|nope}}"]`,
		`"{{item.}}"`, `"{{item..a}}"`, `"{{}}"`, `"{{|stem}}"`, `"{{ä|title}}"`, `"{{x|title}}"`,
	} {
		f.Add(s, ".github/workflows/deploy-prod.yml", `{"a":{"b":"c","n":3},"list":[1]}`, 7)
		f.Add(s, "élan-vital", `{}`, 0)
	}
	f.Fuzz(func(t *testing.T, tmpl, val, itemJSON string, seq int) {
		var v any
		if json.Unmarshal([]byte(tmpl), &v) != nil {
			v = tmpl
		}
		var item map[string]any
		_ = json.Unmarshal([]byte(itemJSON), &item)
		vars := map[string]string{"x": val, "owner": "o", "repo": "r", "head": "h", "workflow_id": val, "gid": val}
		render(v, vars, seq, item)

		if s, ok := v.(string); ok && !strings.Contains(s, "{{") {
			if got := render(s, vars, seq, item); got != s {
				t.Fatalf("no placeholder, yet %q became %#v", s, got)
			}
		}
		if utf8.ValidString(val) {
			for _, mod := range []string{"stem", "title", "upper", "lower"} {
				if out := modify(val, mod); !utf8.ValidString(out) {
					t.Fatalf("modify(%q, %q) = %q: invalid UTF-8", val, mod, out)
				}
			}
		}
	})
}

// FuzzPaths: requireParent reads one path or a list, and what it writes it
// reads back the same.
func FuzzPaths(f *testing.F) {
	for _, s := range []string{`"/a"`, `["/a","/b/{x}"]`, `[]`, `null`, `1`, `{}`, `["a",1]`, `""`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		var p Paths
		if p.UnmarshalJSON([]byte(raw)) != nil {
			return
		}
		if strings.TrimSpace(raw) == "null" && len(p) != 0 {
			t.Fatalf("null became the paths %q", p)
		}
		out, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var q Paths
		if err := q.UnmarshalJSON(out); err != nil {
			t.Fatalf("%q → %v → %s: %v", raw, p, out, err)
		}
		if len(p) != len(q) || (len(p) > 0 && !reflect.DeepEqual(p, q)) {
			t.Fatalf("%q → %q → %s → %q", raw, p, out, q)
		}
	})
}

// FuzzRules: any resources.json either fails to load or serves create, read,
// patch, action and delete calls on its own paths without panicking.
func FuzzRules(f *testing.F) {
	seeds, _ := filepath.Glob("../preset/*/resources.json")
	for _, p := range seeds {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b, `{"title":"t","head":"octocat:feature","base":"main","state":"closed","labels":["a"]}`)
	}
	if len(seeds) == 0 {
		f.Fatal("no preset resources.json: seed corpus would be empty")
	}
	f.Add([]byte(`{"resources":[{"name":"r","collection":"/c","item":"/c/{seq}","defaults":{"id":"{{seq}}","u":"{{uuid}}"},"actions":[{"method":"PUT","path":"/merge","set":{"state":"closed"},"respond":{"ok":"{{item.state}}"}}]}]}`),
		`{"state":"open"}`)
	f.Add([]byte(`{"resources":[{"name":"r","collection":"/c","item":"/c/{seq}","createStatus":1000}]}`), `{}`)
	f.Fuzz(func(t *testing.T, raw []byte, body string) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "resources.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			return
		}
		for _, rule := range s.file.Resources {
			// a loaded rule has only statuses net/http can write (WriteHeader panics outside 100..999)
			sts := []int{rule.CreateStatus, rule.ConflictStatus}
			for _, a := range rule.Actions {
				sts = append(sts, a.Status, a.RequireStatus)
			}
			for _, st := range sts {
				if st != 0 && (st < 100 || st > 999) {
					t.Fatalf("rule %s loaded with status %d", rule.Name, st)
				}
			}
			vars := map[string]string{}
			for _, p := range []*pattern{rule.coll, rule.item} {
				for _, v := range p.vars {
					vars[v] = "1"
				}
			}
			coll, item := rule.coll.fill(vars), rule.item.fill(vars)
			paths := []string{coll, item}
			for _, a := range rule.Actions {
				paths = append(paths, item+a.Path)
			}
			for _, m := range []string{"POST", "GET", "PUT", "PATCH", "DELETE", "HEAD"} {
				for _, p := range paths {
					r := &http.Request{Method: m, URL: &url.URL{Path: p, RawQuery: "state=open&page=2&per_page=1"}, Host: "h", Header: http.Header{}}
					s.Handle(r, []byte(body))
				}
			}
		}
		s.Snapshot()
	})
}
