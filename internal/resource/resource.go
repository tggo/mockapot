// Package resource gives the mock simple state: a POST to a collection creates
// an item, a GET on the item returns it (404 before it exists), PATCH merges,
// DELETE removes, a GET on the collection lists. Rules live in
// <dir>/resources.json:
//
//	{"persist": false,
//	 "resources": [{
//	   "name": "github-repos",
//	   "collection": "/api/v3/orgs/{owner}/repos",
//	   "item": "/api/v3/repos/{owner}/{name}",
//	   "fromBody": {"name": "$.name"},
//	   "conflictStatus": 422,
//	   "defaults": {"id": "{{seq}}", "full_name": "{{owner}}/{{name}}", "permissions": {"admin": true}}
//	 }]}
//
// Variables come from the collection path ({owner}), from the body
// (fromBody), and {seq}, the create counter (for numbered items like PRs).
// In defaults, {{host}} is the Host the client called (links back to the mock).
// {{seq}} counts creates per collection path, so each repo's PRs start at 1.
// The stored item is defaults (with {{var}}, {{seq}}, {{uuid}}, {{sha}},
// {{now}} filled in) overlaid with the request body. A body value that is
// not an object never replaces a default that is one: GitHub takes
// "head": "feature/x" but answers "head": {"ref": "feature/x", "sha": ...},
// so the rule takes the string with fromBody {"head": "$.head"} and shapes it
// in defaults {"head": {"ref": "{{head}}", "sha": "{{sha}}"}}. With persist,
// items are kept in <dir>/resources.state.json across restarts.
package resource

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tggo/mockapot/internal/jsonpath"
)

type Rule struct {
	Name       string            `json:"name"`
	Collection string            `json:"collection"`         // POST creates, GET lists
	Item       string            `json:"item"`               // GET, PATCH, PUT, DELETE
	FromBody   map[string]string `json:"fromBody,omitempty"` // var -> JSONPath in the create body
	// AfterSeparator keeps the part of a fromBody value after the first
	// separator, when there is one: GitHub's PR head "octocat:feature" →
	// "feature" with {"head": ":"}.
	AfterSeparator map[string]string `json:"afterSeparator,omitempty"`
	ConflictStatus int               `json:"conflictStatus,omitempty"` // when the item exists; default 409
	ConflictBody   json.RawMessage   `json:"conflictBody,omitempty"`   // its JSON body; default {"message": "already exists: <item>"}
	Defaults       json.RawMessage   `json:"defaults,omitempty"`       // object merged under the body
	// Upsert: items are made by PUT on the item path only (GitHub's
	// PUT .../environments/{name}), so item vars may come from that path; the
	// collection answers GET and refuses POST. The collection may sit
	// elsewhere (PUT /orgs/{o}/teams/{t}/repos/{owner}/{repo} lists under
	// /repos/{owner}/{repo}/teams) as long as its vars are item vars.
	Upsert bool `json:"upsert,omitempty"`

	// Lifecycle (lifecycle.go): list shape and filters, action endpoints.
	Filters        map[string]string            `json:"filters,omitempty"`
	FilterDefaults map[string]string            `json:"filterDefaults,omitempty"`
	Paginate       bool                         `json:"paginate,omitempty"`
	NewestFirst    bool                         `json:"newestFirst,omitempty"`
	ListWrap       *Wrap                        `json:"listWrap,omitempty"`
	ListIn         string                       `json:"listIn,omitempty"`
	ListWhere      map[string]string            `json:"listWhere,omitempty"`
	CreateStatus   int                          `json:"createStatus,omitempty"`
	ValueMap       map[string]map[string]string `json:"valueMap,omitempty"`
	RequireParent  Paths                        `json:"requireParent,omitempty"`
	SeqIn          string                       `json:"seqIn,omitempty"`
	OnPatch        []Change                     `json:"onPatch,omitempty"`
	Actions        []Action                     `json:"actions,omitempty"`

	coll, item, listIn, seqIn *pattern
	parents                   []*pattern
}

// entry remembers where an item was created, so a list of /orgs/a/projects
// does not depend on the item path repeating {org}.
type entry struct {
	Key  string `json:"key"`  // item path
	Coll string `json:"coll"` // collection path it belongs to
}

type File struct {
	Persist   bool    `json:"persist,omitempty"`
	Resources []*Rule `json:"resources"`
}

// Store holds the rules and the items (rule name -> item path -> object).
type Store struct {
	// PublicHost, when set, is what {{host}} gives instead of the Host the
	// client called (localhost:8080 and 127.0.0.1:8080 would differ).
	PublicHost string

	mu  sync.Mutex
	dir string
	// stateDir holds resources.state.json (default: dir). A session sets it
	// with UseState, and then the state is saved whatever persist says.
	stateDir string
	always   bool
	file     File
	items    map[string]map[string]map[string]any
	order    map[string][]entry // creation order per rule, for listing
	seqs     map[string]int     // creates per collection path ({seq})
}

func (s *Store) rulesPath() string { return filepath.Join(s.dir, "resources.json") }
func (s *Store) statePath() string {
	if s.stateDir != "" {
		return filepath.Join(s.stateDir, "resources.state.json")
	}
	return filepath.Join(s.dir, "resources.state.json")
}

// UseState drops the items in memory and takes them from dir (a session's
// state dir; empty when new). From then on every change is saved there.
func (s *Store) UseState(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stateDir, s.always = dir, true
	s.items, s.order, s.seqs = map[string]map[string]map[string]any{}, map[string][]entry{}, map[string]int{}
	s.loadState()
}

// Open reads <dir>/resources.json (missing = no rules) and, with persist, the saved state.
func Open(dir string) (*Store, error) {
	s := &Store{dir: dir}
	return s, s.Reload()
}

// Reload re-reads the rules; items are kept.
func (s *Store) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var f File
	b, err := os.ReadFile(s.rulesPath())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(b, &f); err != nil {
			return fmt.Errorf("resources.json: %w", err)
		}
	}
	for _, r := range f.Resources {
		if err := r.compile(); err != nil {
			return err
		}
	}
	s.file = f
	if s.items == nil {
		s.items, s.order, s.seqs = map[string]map[string]map[string]any{}, map[string][]entry{}, map[string]int{}
		if f.Persist {
			s.loadState()
		}
	}
	return nil
}

func (r *Rule) compile() error {
	if r.Name == "" || r.Collection == "" || r.Item == "" {
		return fmt.Errorf("resource rule needs name, collection and item")
	}
	var err error
	if r.coll, err = compile(r.Collection); err != nil {
		return err
	}
	if r.item, err = compile(r.Item); err != nil {
		return err
	}
	known := map[string]bool{"seq": true, "gid": true} // {seq}: the create counter (PR numbers); {gid}: a store-wide id
	for _, v := range r.coll.vars {
		known[v] = true
	}
	for v, p := range r.FromBody {
		if err := jsonpath.Valid(p); err != nil {
			return fmt.Errorf("resource %s fromBody %s: %w", r.Name, v, err)
		}
		known[v] = true
	}
	if err := checkStatus(r.Name, "conflictStatus", r.ConflictStatus); err != nil {
		return err
	}
	if err := checkStatus(r.Name, "createStatus", r.CreateStatus); err != nil {
		return err
	}
	if len(r.ConflictBody) > 0 && !json.Valid(r.ConflictBody) {
		return fmt.Errorf("resource %s: conflictBody is not valid JSON", r.Name)
	}
	for v := range r.AfterSeparator {
		if _, ok := r.FromBody[v]; !ok {
			return fmt.Errorf("resource %s: afterSeparator %s is not a fromBody var", r.Name, v)
		}
	}
	if r.Upsert {
		inItem := map[string]bool{}
		for _, v := range r.item.vars {
			inItem[v] = true
		}
		for _, v := range r.coll.vars {
			if !inItem[v] {
				return fmt.Errorf("resource %s: upsert collection var {%s} is not in the item path", r.Name, v)
			}
		}
		for _, v := range r.item.vars {
			known[v] = true
		}
	}
	for _, v := range r.item.vars {
		if !known[v] {
			return fmt.Errorf("resource %s: item var {%s} comes neither from the collection path nor fromBody", r.Name, v)
		}
	}
	if len(r.Defaults) > 0 {
		var m map[string]any
		if json.Unmarshal(r.Defaults, &m) != nil {
			return fmt.Errorf("resource %s: defaults must be a JSON object", r.Name)
		}
	}
	return r.compileLifecycle(known)
}

// checkStatus: 0 is the default; anything else must be a status net/http
// can write (WriteHeader panics outside 100..999).
func checkStatus(rule, field string, st int) error {
	if st != 0 && (st < 100 || st > 999) {
		return fmt.Errorf("resource %s: %s %d is not an HTTP status (100..999, or 0 for the default)", rule, field, st)
	}
	return nil
}

// ErrExists: Add was given a name that is already taken, without saying
// whether to replace the rule or add a route next to it.
var ErrExists = errors.New("a resource rule with this name exists")

// Add saves a rule into resources.json. A new name is added. For a name that
// is taken, mode says what to do: "replace" drops the rules of that name,
// "append" keeps them and adds this one as another route to the same items
// (rules share their items by name: a template "generate" endpoint that
// creates repos GET /repos/{o}/{n} then finds). Anything else is ErrExists.
func (s *Store) Add(r *Rule, mode string) error {
	if err := r.compile(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rules := []*Rule{}
	taken := false
	for _, x := range s.file.Resources {
		if x.Name != r.Name {
			rules = append(rules, x)
			continue
		}
		taken = true
		if mode == "append" && x.Collection == r.Collection && x.Item == r.Item {
			return fmt.Errorf("rule %q already has collection %s and item %s: change one of them, or replace", r.Name, r.Collection, r.Item)
		}
		if mode != "replace" {
			rules = append(rules, x)
		}
	}
	if taken && mode != "replace" && mode != "append" {
		return ErrExists
	}
	s.file.Resources = append(rules, r)
	b, _ := json.MarshalIndent(s.file, "", "  ")
	return os.WriteFile(s.rulesPath(), append(b, '\n'), 0o644)
}

// Reset forgets every item (and the saved state).
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items, s.order, s.seqs = map[string]map[string]map[string]any{}, map[string][]entry{}, map[string]int{}
	os.Remove(s.statePath())
}

// Snapshot is what GET /__admin/resources shows.
type Snapshot struct {
	Persist bool                      `json:"persist"`
	Rules   []*Rule                   `json:"rules"`
	Items   map[string]map[string]any `json:"items"` // rule -> item path -> object
}

func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Snapshot{Persist: s.file.Persist, Rules: s.file.Resources, Items: map[string]map[string]any{}}
	if out.Rules == nil {
		out.Rules = []*Rule{}
	}
	for name, m := range s.items {
		out.Items[name] = map[string]any{}
		for k, v := range m {
			out.Items[name][k] = clone(v)
		}
	}
	return out
}

// Result of handling a request.
type Result struct {
	Status int
	Body   any
	Rule   string
	Note   string
}

// Handle answers r if a rule covers its path; ok=false otherwise.
// The returned Body is a copy: the caller serialises it after the lock is
// released, while another request may be patching the stored item.
func (s *Store) Handle(r *http.Request, body []byte) (Result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.handle(r, body)
	res.Body = clone(res.Body)
	return res, ok
}

func (s *Store) host(r *http.Request) string {
	if s.PublicHost != "" {
		return s.PublicHost
	}
	return r.Host
}

func (s *Store) handle(r *http.Request, body []byte) (res Result, ok bool) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if res, ok := s.action(r, path, body); ok {
		return res, true
	}
	for _, rule := range s.file.Resources {
		if vars, hit := rule.item.match(path); hit {
			vars["host"] = s.host(r)
			return s.onItem(rule, r.Method, path, vars, body), true
		}
		if vars, hit := rule.coll.match(path); hit {
			vars["host"] = s.host(r)
			switch r.Method {
			case http.MethodPost:
				if rule.Upsert {
					return Result{Status: http.StatusMethodNotAllowed, Rule: rule.Name, Body: errBody("method not allowed"), Note: "upsert: PUT the item"}, true
				}
				return s.create(rule, vars, body), true
			case http.MethodGet, http.MethodHead:
				return s.listItems(rule, rule.listKey(vars), vars, r.URL.Query()), true
			}
		}
	}
	return Result{}, false
}

func (s *Store) create(rule *Rule, vars map[string]string, body []byte) Result {
	var in map[string]any
	if len(strings.TrimSpace(string(body))) > 0 {
		if json.Unmarshal(body, &in) != nil {
			return Result{Status: 400, Rule: rule.Name, Body: errBody("body must be a JSON object"), Note: "bad body"}
		}
	}
	if in == nil {
		in = map[string]any{}
	}
	for v, p := range rule.FromBody {
		vals, _ := jsonpath.Find(in, p)
		if len(vals) != 1 || jsonpath.String(vals[0]) == "" {
			return Result{Status: 422, Rule: rule.Name, Body: errBody("missing " + p + " in body"), Note: "no " + v}
		}
		vars[v] = jsonpath.String(vals[0])
		if sep := rule.AfterSeparator[v]; sep != "" {
			if _, after, ok := strings.Cut(vars[v], sep); ok && after != "" {
				vars[v] = after
			}
		}
		if m, ok := rule.ValueMap[v][vars[v]]; ok {
			vars[v] = m
		}
	}
	if len(rule.parents) > 0 && !s.anyParent(rule, vars) {
		return Result{Status: 404, Rule: rule.Name, Body: errBody("Not Found"), Note: "no parent " + rule.parents[0].fill(vars)}
	}
	coll := rule.listKey(vars)
	seqKey := rule.seqKey(vars)
	n := s.seqs[seqKey] + 1
	vars["seq"] = strconv.Itoa(n)
	vars["gid"] = strconv.Itoa(s.seqs[gidKey] + 1)
	key := rule.item.fill(vars)
	if s.items[rule.Name] == nil {
		s.items[rule.Name] = map[string]map[string]any{}
	}
	if _, exists := s.items[rule.Name][key]; exists {
		st := rule.ConflictStatus
		if st == 0 {
			st = http.StatusConflict
		}
		var body any = errBody("already exists: " + key)
		if len(rule.ConflictBody) > 0 {
			body = json.RawMessage(rule.ConflictBody)
		}
		return Result{Status: st, Rule: rule.Name, Body: body, Note: "exists " + key}
	}
	s.seqs[seqKey] = n
	s.seqs[gidKey]++
	obj := s.defaults(rule, vars, n)
	overlay(obj, in)
	s.items[rule.Name][key] = obj
	s.order[rule.Name] = append(s.order[rule.Name], entry{key, coll})
	s.save()
	if rule.CreateStatus == http.StatusNoContent {
		return Result{Status: http.StatusNoContent, Rule: rule.Name, Note: "created " + key}
	}
	st := rule.CreateStatus
	if st == 0 {
		st = http.StatusCreated
	}
	return Result{Status: st, Rule: rule.Name, Body: obj, Note: "created " + key}
}

func (s *Store) onItem(rule *Rule, method, key string, vars map[string]string, body []byte) Result {
	obj, ok := s.items[rule.Name][key]
	if !ok && method != http.MethodPut {
		return Result{Status: 404, Rule: rule.Name, Body: errBody("Not Found"), Note: "no " + key}
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return Result{Status: 200, Rule: rule.Name, Body: obj, Note: "get " + key}
	case http.MethodDelete:
		delete(s.items[rule.Name], key)
		kept := s.order[rule.Name][:0]
		for _, e := range s.order[rule.Name] {
			if e.Key != key {
				kept = append(kept, e)
			}
		}
		s.order[rule.Name] = kept
		s.save()
		return Result{Status: http.StatusNoContent, Rule: rule.Name, Note: "deleted " + key}
	case http.MethodPatch, http.MethodPut:
		in := map[string]any{} // an empty body is fine (PUT .../environments/{name} has none)
		if len(strings.TrimSpace(string(body))) > 0 && json.Unmarshal(body, &in) != nil || in == nil {
			return Result{Status: 400, Rule: rule.Name, Body: errBody("body must be a JSON object"), Note: "bad body"}
		}
		status := 200
		if !ok { // PUT creates
			if s.items[rule.Name] == nil {
				s.items[rule.Name] = map[string]map[string]any{}
			}
			coll := rule.listKey(vars)
			s.seqs[rule.seqKey(vars)]++
			s.seqs[gidKey]++
			vars["gid"] = strconv.Itoa(s.seqs[gidKey])
			obj, status = s.defaults(rule, vars, s.seqs[rule.seqKey(vars)]), http.StatusCreated
			s.order[rule.Name] = append(s.order[rule.Name], entry{key, coll})
		}
		if method == http.MethodPatch {
			for _, f := range rule.Filters { // a null state would hide the item from every filtered list
				if v, ok := in[f]; ok && v == nil {
					delete(in, f)
				}
			}
		}
		overlay(obj, in)
		if method == http.MethodPatch {
			rule.patched(obj, in, vars)
		}
		s.items[rule.Name][key] = obj
		s.save()
		if status == http.StatusCreated && rule.CreateStatus != 0 { // GitHub answers PUT .../teams/{t}/repos/... with 204
			status = rule.CreateStatus
		}
		if status == http.StatusNoContent {
			return Result{Status: status, Rule: rule.Name, Note: strings.ToLower(method) + " " + key}
		}
		return Result{Status: status, Rule: rule.Name, Body: obj, Note: strings.ToLower(method) + " " + key}
	}
	return Result{Status: http.StatusMethodNotAllowed, Rule: rule.Name, Body: errBody("method not allowed"), Note: method}
}

// defaults renders the rule's defaults (see render).
func (s *Store) defaults(rule *Rule, vars map[string]string, seq int) map[string]any {
	obj := map[string]any{}
	if len(rule.Defaults) == 0 {
		return obj
	}
	json.Unmarshal(rule.Defaults, &obj)
	return render(obj, vars, seq, nil).(map[string]any)
}

// render fills templates in a decoded JSON value, in place: {{var}} from
// vars, {{seq}} (a number when it is the whole string), {{uuid}}, {{sha}}
// (a git object id), {{now}}, {{item.a.b}} from item (keeping its JSON type
// when it is the whole string), and modifiers {{var|stem|title}}.
func render(v any, vars map[string]string, seq int, item map[string]any) any {
	switch t := v.(type) {
	case string:
		if t == "{{seq}}" && seq > 0 {
			return seq
		}
		if t == "{{gid}}" {
			if n, err := strconv.Atoi(vars["gid"]); err == nil {
				return n
			}
		}
		if m := placeholder.FindStringSubmatch(t); m != nil && m[0] == t && strings.HasPrefix(m[1], "item.") && m[2] == "" {
			if x, ok := field(item, strings.TrimPrefix(m[1], "item.")); ok {
				return clone(x)
			}
		}
		return placeholder.ReplaceAllStringFunc(t, func(whole string) string {
			parts := strings.Split(whole[2:len(whole)-2], "|")
			val, ok := lookup(parts[0], vars, seq, item)
			if !ok {
				return whole
			}
			for _, mod := range parts[1:] {
				val = modify(val, mod)
			}
			return val
		})
	case map[string]any:
		for k, c := range t {
			t[k] = render(c, vars, seq, item)
		}
	case []any:
		for i, c := range t {
			t[i] = render(c, vars, seq, item)
		}
	}
	return v
}

func lookup(name string, vars map[string]string, seq int, item map[string]any) (string, bool) {
	switch name {
	case "seq":
		return strconv.Itoa(seq), seq > 0
	case "uuid":
		return uuid(), true
	case "sha":
		var b [20]byte
		rand.Read(b[:])
		return fmt.Sprintf("%x", b), true
	case "now":
		return time.Now().UTC().Format(time.RFC3339), true
	}
	if strings.HasPrefix(name, "item.") {
		x, ok := field(item, strings.TrimPrefix(name, "item."))
		if !ok {
			return "", false
		}
		return jsonpath.String(x), true
	}
	x, ok := vars[name]
	return x, ok
}

// overlay copies the body onto the item, except where the item has an object
// and the body a plain value: the shaped default stays (see package doc).
func overlay(obj, in map[string]any) {
	for k, v := range in {
		if _, isObj := obj[k].(map[string]any); isObj {
			if _, inObj := v.(map[string]any); !inObj {
				continue
			}
		}
		obj[k] = v
	}
}

var placeholder = regexp.MustCompile(`\{\{([A-Za-z_][A-Za-z0-9_.]*)((?:\|[a-z]+)*)\}\}`)

func errBody(msg string) map[string]string { return map[string]string{"message": msg} }

type state struct {
	Seqs  map[string]int                       `json:"seqs"`
	Items map[string]map[string]map[string]any `json:"items"`
	Order map[string][]entry                   `json:"order"`
}

func (s *Store) save() {
	if !s.file.Persist && !s.always {
		return
	}
	b, err := json.MarshalIndent(state{s.seqs, s.items, s.order}, "", "  ")
	if err == nil {
		err = writeFileSync(s.statePath(), b)
	}
	if err != nil { // the change stays in memory; say that it is not on disk
		log.Printf("resource state not saved to %s: %v", s.statePath(), err)
	}
}

// writeFileSync writes and renames: a kill mid-write leaves the previous
// state, not half a file. The file is synced before the rename, so a power
// cut does not leave an empty file under the final name.
func writeFileSync(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Store) loadState() {
	b, err := os.ReadFile(s.statePath())
	if err != nil {
		return
	}
	var st state
	if json.Unmarshal(b, &st) == nil && st.Items != nil {
		s.seqs, s.items, s.order = st.Seqs, st.Items, st.Order
		if s.seqs == nil {
			s.seqs = map[string]int{}
		}
		if _, ok := s.seqs[gidKey]; !ok { // state from before {{gid}}: start above every create so far
			sum := 0
			for _, n := range s.seqs {
				sum += n
			}
			s.seqs[gidKey] = sum
		}
		if s.order == nil {
			s.order = map[string][]entry{}
		}
	}
}

// ---------- path patterns ----------

type pattern struct {
	tmpl string
	re   *regexp.Regexp
	vars []string
}

var varRe = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func compile(tmpl string) (*pattern, error) {
	if !strings.HasPrefix(tmpl, "/") {
		return nil, fmt.Errorf("path %q must start with /", tmpl)
	}
	tmpl = strings.TrimSuffix(tmpl, "/")
	p := &pattern{tmpl: tmpl}
	var b strings.Builder
	b.WriteString("^")
	last := 0
	for _, m := range varRe.FindAllStringSubmatchIndex(tmpl, -1) {
		b.WriteString(regexp.QuoteMeta(tmpl[last:m[0]]))
		b.WriteString("([^/]+)")
		p.vars = append(p.vars, tmpl[m[2]:m[3]])
		last = m[1]
	}
	b.WriteString(regexp.QuoteMeta(tmpl[last:]))
	b.WriteString("$")
	var err error
	p.re, err = regexp.Compile(b.String())
	return p, err
}

func (p *pattern) match(path string) (map[string]string, bool) {
	m := p.re.FindStringSubmatch(path)
	if m == nil {
		return nil, false
	}
	vars := map[string]string{}
	for i, v := range p.vars {
		vars[v] = m[i+1]
	}
	return vars, true
}

func (p *pattern) fill(vars map[string]string) string {
	return varRe.ReplaceAllStringFunc(p.tmpl, func(m string) string { return vars[m[1:len(m)-1]] })
}

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Names lists rule names (for status).
func (s *Store) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.file.Resources {
		out = append(out, r.Name)
	}
	sort.Strings(out)
	return out
}

// clone deep-copies a decoded JSON value (maps, slices, scalars).
func clone(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, c := range t {
			m[k] = clone(c)
		}
		return m
	case []any:
		a := make([]any, len(t))
		for i, c := range t {
			a[i] = clone(c)
		}
		return a
	}
	return v
}
