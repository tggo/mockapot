package resource

// Lifecycle fields of a rule: how lists are filtered and shaped, and what
// action endpoints do to an item. All optional; a rule without them works as
// before (POST creates, GET lists the array, PATCH merges).
//
//	"filters":        {"state": "state"}         ?state=open keeps items whose state is "open"; "all" keeps all
//	"filterDefaults": {"state": "open"}          the value when the query has none (GitHub lists open PRs)
//	"paginate":       true                       ?per_page= (default 30, max 100) and ?page=
//	"newestFirst":    true                       list the last created first
//	"listWrap":       {"items": "workflow_runs", "count": "total_count"}
//	"listIn":         "/repos/{owner}/{repo}/actions/runs"   the list an item is created into and a GET lists from,
//	                                              when it is not the request's collection path (a dispatch creates a run)
//	"listWhere":      {"path": ".github/workflows/{{workflow_id}}"}   keep items whose field equals the filled template
//	"createStatus":   204                        answer a create with this status (204: no body)
//	"valueMap":       {"event": {"APPROVE": "APPROVED"}}   a fromBody value stored as another
//	"requireParent":  "/repos/{owner}/{repo}/pulls/{number}"  create is 404 unless an item with this path (or one of a list) exists
//	"seqIn":          "/repos/{owner}/{repo}/numbers"  the counter {seq} comes from (issues and pulls share numbers)
//	"onPatch":        [{"when": {"state": "closed"}, "set": {"closed_at": "{{now}}"}}]
//	"actions":        [{"method": "PUT", "path": "/merge", "require": {"state": "open"},
//	                    "set": {"state": "closed", "merged": true, "merged_at": "{{now}}"},
//	                    "respond": {"merged": true, "sha": "{{item.merge_commit_sha}}"}}]
//
// Templates in set/respond/defaults take {{var}} (path and body vars),
// {{now}}, {{uuid}}, {{sha}}, {{seq}}, {{gid}}, {{item.a.b}} (in respond the item after set, in set the item before it) and
// modifiers: {{workflow_id|stem|title}} turns "deploy-prod.yml" into "Deploy prod".

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tggo/mockapot/internal/jsonpath"
)

// Wrap shapes a list as an object: {"total_count": 2, "workflow_runs": [...]}.
type Wrap struct {
	Items string `json:"items"`
	Count string `json:"count,omitempty"`
}

// Change is applied after a PATCH whose body has every "when" field with
// that value.
type Change struct {
	When map[string]any `json:"when"`
	Set  map[string]any `json:"set"`
}

// Action is an endpoint under the item path (item + path) that changes the
// item or reads a field of it.
type Action struct {
	Method string `json:"method"`
	Path   string `json:"path"` // "/merge", appended to the item path
	// WhenBody picks this action when the body has these values (several
	// actions on one path: approve and reject).
	WhenBody map[string]any `json:"whenBody,omitempty"`
	// Require: the item must have these values, or the answer is
	// RequireStatus (default 409) with RequireMessage.
	Require        map[string]any `json:"require,omitempty"`
	RequireStatus  int            `json:"requireStatus,omitempty"`
	RequireMessage string         `json:"requireMessage,omitempty"`
	Set            map[string]any `json:"set,omitempty"`
	Status         int            `json:"status,omitempty"` // default 200; 204 answers no body
	// The answer: Respond (a template), else the item field RespondField
	// (wrapped with Wrap when it is a list), else the item.
	Respond      json.RawMessage `json:"respond,omitempty"`
	RespondField string          `json:"respondField,omitempty"`
	Wrap         *Wrap           `json:"wrap,omitempty"`

	pat *pattern
}

func (r *Rule) compileLifecycle(known map[string]bool) error {
	if r.ListIn != "" {
		p, err := compile(r.ListIn)
		if err != nil {
			return fmt.Errorf("resource %s listIn: %w", r.Name, err)
		}
		for _, v := range p.vars {
			if !known[v] {
				return fmt.Errorf("resource %s: listIn var {%s} comes neither from the collection path nor fromBody", r.Name, v)
			}
		}
		r.listIn = p
	}
	r.parents = nil
	for _, rp := range r.RequireParent {
		p, err := compile(rp)
		if err != nil {
			return fmt.Errorf("resource %s requireParent: %w", r.Name, err)
		}
		for _, v := range p.vars {
			if !known[v] {
				return fmt.Errorf("resource %s: requireParent var {%s} is unknown", r.Name, v)
			}
		}
		r.parents = append(r.parents, p)
	}
	if r.SeqIn != "" {
		p, err := compile(r.SeqIn)
		if err != nil {
			return fmt.Errorf("resource %s seqIn: %w", r.Name, err)
		}
		for _, v := range p.vars {
			if !known[v] || v == "seq" || v == "gid" {
				return fmt.Errorf("resource %s: seqIn var {%s} is unknown", r.Name, v)
			}
		}
		r.seqIn = p
	}
	for v := range r.ValueMap {
		if _, ok := r.FromBody[v]; !ok {
			return fmt.Errorf("resource %s: valueMap %s is not a fromBody var", r.Name, v)
		}
	}
	if r.ListWrap != nil && r.ListWrap.Items == "" {
		return fmt.Errorf("resource %s: listWrap needs items", r.Name)
	}
	for i := range r.Actions {
		a := &r.Actions[i]
		a.Method = strings.ToUpper(a.Method)
		if a.Method == "" || !strings.HasPrefix(a.Path, "/") {
			return fmt.Errorf("resource %s actions[%d]: needs method and a path starting with /", r.Name, i)
		}
		for field, st := range map[string]int{"status": a.Status, "requireStatus": a.RequireStatus} {
			if err := checkStatus(r.Name, fmt.Sprintf("actions[%d] %s", i, field), st); err != nil {
				return err
			}
		}
		if len(a.Respond) > 0 && !json.Valid(a.Respond) {
			return fmt.Errorf("resource %s actions[%d]: respond is not valid JSON", r.Name, i)
		}
		if a.Wrap != nil && a.Wrap.Items == "" {
			return fmt.Errorf("resource %s actions[%d]: wrap needs items", r.Name, i)
		}
		p, err := compile(r.Item + a.Path)
		if err != nil {
			return fmt.Errorf("resource %s actions[%d]: %w", r.Name, i, err)
		}
		a.pat = p
	}
	return nil
}

// listKey is the list an item belongs to: listIn when set, else the
// collection path the create came to.
func (r *Rule) listKey(vars map[string]string) string {
	if r.listIn != nil {
		return r.listIn.fill(vars)
	}
	return r.coll.fill(vars)
}

// action answers an action endpoint; ok=false when no action of any rule
// matches the method, path and body.
func (s *Store) action(r *http.Request, path string, body []byte) (Result, bool) {
	var in map[string]any
	if len(strings.TrimSpace(string(body))) > 0 {
		json.Unmarshal(body, &in) // a non-object body simply matches no whenBody
	}
	for _, rule := range s.file.Resources {
		for i := range rule.Actions {
			a := &rule.Actions[i]
			vars, hit := a.pat.match(path)
			if !hit || a.Method != r.Method && !(a.Method == http.MethodGet && r.Method == http.MethodHead) || !has(in, a.WhenBody) {
				continue
			}
			vars["host"] = s.host(r)
			key := rule.item.fill(vars)
			obj, ok := s.items[rule.Name][key]
			if !ok {
				return Result{Status: 404, Rule: rule.Name, Body: errBody("Not Found"), Note: "no " + key}, true
			}
			if !has(obj, a.Require) {
				st := a.RequireStatus
				if st == 0 {
					st = http.StatusConflict
				}
				msg := a.RequireMessage
				if msg == "" {
					msg = fmt.Sprintf("%s %s needs %v", a.Method, a.Path, a.Require)
				}
				return Result{Status: st, Rule: rule.Name, Body: errBody(msg), Note: "refused " + a.Path}, true
			}
			if len(a.Set) > 0 {
				for k, v := range render(clone(a.Set), vars, 0, obj).(map[string]any) {
					obj[k] = v
				}
				s.save()
			}
			res := Result{Status: a.Status, Rule: rule.Name, Note: strings.ToLower(a.Method) + " " + key + a.Path}
			if res.Status == 0 {
				res.Status = 200
			}
			switch {
			case res.Status == http.StatusNoContent:
			case len(a.Respond) > 0:
				var v any
				json.Unmarshal(a.Respond, &v)
				res.Body = render(v, vars, 0, obj)
			case a.RespondField != "":
				v, _ := field(obj, a.RespondField)
				if v == nil {
					v = []any{}
				}
				if list, isList := v.([]any); isList && a.Wrap != nil {
					v = wrap(a.Wrap, list, len(list))
				}
				res.Body = v
			default:
				res.Body = obj
			}
			return res, true
		}
	}
	return Result{}, false
}

// listItems applies listWhere, filters, order and pagination.
func (s *Store) listItems(rule *Rule, key string, vars map[string]string, q url.Values) Result {
	where := map[string]string{}
	for f, tmpl := range rule.ListWhere {
		where[f] = render(tmpl, vars, 0, nil).(string)
	}
	out := []any{}
	for _, e := range s.order[rule.Name] {
		obj, ok := s.items[rule.Name][e.Key]
		if !ok || e.Coll != key || !fieldsEqual(obj, where) {
			continue
		}
		keep := true
		for param, f := range rule.Filters {
			want := q.Get(param)
			if want == "" {
				want = rule.FilterDefaults[param]
			}
			if want != "" && want != "all" && !fieldsEqual(obj, map[string]string{f: want}) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, obj)
		}
	}
	if rule.NewestFirst {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	total := len(out)
	if rule.Paginate {
		per := atoiIn(q.Get("per_page"), 30, 1, 100)
		page := atoiIn(q.Get("page"), 1, 1, 1<<20)
		from := min((page-1)*per, total)
		out = out[from:min(from+per, total)]
	}
	res := Result{Status: 200, Rule: rule.Name, Note: fmt.Sprintf("list %d of %d", len(out), total)}
	if rule.ListWrap != nil {
		res.Body = wrap(rule.ListWrap, out, total)
	} else {
		res.Body = out
	}
	return res
}

// patched applies the rule's onPatch changes the patch body asks for.
func (rule *Rule) patched(obj, in map[string]any, vars map[string]string) {
	for _, c := range rule.OnPatch {
		if len(c.When) > 0 && has(in, c.When) {
			for k, v := range render(clone(c.Set), vars, 0, obj).(map[string]any) {
				obj[k] = v
			}
		}
	}
}

// seqKey is the counter {seq} comes from: seqIn when set (issues and pulls
// share numbers per repo), else the list the item goes into.
func (r *Rule) seqKey(vars map[string]string) string {
	if r.seqIn != nil {
		return r.seqIn.fill(vars)
	}
	return r.listKey(vars)
}

// gidKey counts {{gid}}: ids unique in the whole store, as GitHub's are.
const gidKey = "\x00gid"

// Paths is one path or a list of them in JSON ("requireParent": "/a" or ["/a", "/b"]).
type Paths []string

func (p *Paths) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		return nil // "requireParent": null is no parent, not a path ""
	}
	var one string
	if json.Unmarshal(b, &one) == nil {
		*p = Paths{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("a path or a list of paths: %w", err)
	}
	*p = many
	return nil
}

func (p Paths) MarshalJSON() ([]byte, error) {
	if len(p) == 1 {
		return json.Marshal(p[0])
	}
	return json.Marshal([]string(p))
}

func (s *Store) anyParent(rule *Rule, vars map[string]string) bool {
	for _, p := range rule.parents {
		if s.parentExists(p.fill(vars)) {
			return true
		}
	}
	return false
}

// Get returns a copy of the item at path, under any rule.
func (s *Store) Get(path string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.items {
		if obj, ok := m[path]; ok {
			return clone(obj).(map[string]any), true
		}
	}
	return nil, false
}

// Patch sets fields of the item at path and returns a copy of it.
func (s *Store) Patch(path string, fields map[string]any) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.items {
		if obj, ok := m[path]; ok {
			for k, v := range fields {
				obj[k] = clone(v)
			}
			s.save()
			return clone(obj).(map[string]any), true
		}
	}
	return nil, false
}

// Update runs fn on the item at path under the store lock (a read-modify-
// write that no other request can interleave) and returns a copy after it.
func (s *Store) Update(path string, fn func(obj map[string]any)) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.items {
		if obj, ok := m[path]; ok {
			fn(obj)
			s.save()
			return clone(obj).(map[string]any), true
		}
	}
	return nil, false
}

// Items lists copies of a rule's items in a list (collection path), oldest first.
func (s *Store) Items(rule, list string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for _, e := range s.order[rule] {
		if obj, ok := s.items[rule][e.Key]; ok && e.Coll == list {
			out = append(out, clone(obj).(map[string]any))
		}
	}
	return out
}

// parentExists: an item with this path exists under any rule.
func (s *Store) parentExists(path string) bool {
	for _, m := range s.items {
		if _, ok := m[path]; ok {
			return true
		}
	}
	return false
}

func wrap(w *Wrap, list []any, total int) map[string]any {
	m := map[string]any{w.Items: list}
	if w.Count != "" {
		m[w.Count] = total
	}
	return m
}

// has: every key of want is in m with an equal value (as JSON text).
func has(m map[string]any, want map[string]any) bool {
	for k, w := range want {
		v, ok := field(m, k)
		if !ok || !sameJSON(v, w) {
			return false
		}
	}
	return true
}

func fieldsEqual(obj map[string]any, want map[string]string) bool {
	for f, w := range want {
		v, ok := field(obj, f)
		if !ok || jsonpath.String(v) != w {
			return false
		}
	}
	return true
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// field follows "a.b.c" through nested objects.
func field(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, p := range strings.Split(path, ".") {
		o, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = o[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func atoiIn(s string, def, lo, hi int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < lo {
		return def // GitHub treats a bad per_page or page as absent
	}
	return min(n, hi)
}

// modify applies template modifiers: stem ("dir/deploy-prod.yml" →
// "deploy-prod"), title ("deploy-prod" → "Deploy prod"), upper, lower.
func modify(v, mod string) string {
	switch mod {
	case "stem":
		if i := strings.LastIndex(v, "/"); i >= 0 {
			v = v[i+1:]
		}
		if i := strings.LastIndex(v, "."); i > 0 {
			v = v[:i]
		}
	case "title":
		v = strings.NewReplacer("-", " ", "_", " ").Replace(v)
		if r, n := utf8.DecodeRuneInString(v); n > 0 && r != utf8.RuneError {
			v = string(unicode.ToUpper(r)) + v[n:]
		}
	case "upper":
		v = strings.ToUpper(v)
	case "lower":
		v = strings.ToLower(v)
	}
	return v
}

// Upsert runs fn on the item at path under rule, making an empty one (listed
// under coll) when there is none, for answers the glue keeps itself (a repo's
// custom property values).
func (s *Store) Upsert(rule, path, coll string, fn func(obj map[string]any)) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items[rule] == nil {
		s.items[rule] = map[string]map[string]any{}
	}
	obj, ok := s.items[rule][path]
	if !ok {
		obj = map[string]any{}
		s.items[rule][path] = obj
		s.order[rule] = append(s.order[rule], entry{path, coll})
	}
	fn(obj)
	s.save()
	return clone(obj).(map[string]any)
}
