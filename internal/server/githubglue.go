package server

// GitHub glue between the preset's resource rules and the pushed repos of
// -git-store. Rules hold the records (repos, pulls, issues, rulesets); git
// holds branches and commits. This file joins them where GitHub does:
//
//	POST  .../pulls                 422 when head or base is not a branch; head.sha/base.sha are the branch tips
//	PATCH /repos/{o}/{r}            default_branch must be a branch (422); HEAD follows it
//	POST  .../actions/workflows/{f}/dispatches   404 when .github/workflows/{f} is not on the ref
//	POST  /repos/{to}/{tr}/generate copies the template's repo (its default branch, or all with include_all_branches)
//	GET   .../pulls/{n}/files       head against base from git
//	GET|POST|PUT|DELETE .../issues/{n}/labels[/{name}]   labels kept on the PR or issue record
//	GET   .../rules/branches/{b}    rules of active rulesets whose conditions match the branch
//
// Git checks run only when the repo exists in the store; in sink mode or
// before the first push the rules answer alone. Nothing here runs unless the
// GitHub preset's rules are loaded.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/tggo/mockapot/internal/gitrepo"
	"github.com/tggo/mockapot/internal/resource"
)

var ghRepoPath = regexp.MustCompile(`^(/api/v3)?/repos/([^/]+)/([^/]+)(/.*)?$`)

type ghReq struct {
	prefix, owner, repo, rest string // rest: "/pulls/3/files", "" for the repo itself
}

func (q ghReq) path(p string) string { return q.prefix + "/repos/" + q.owner + "/" + q.repo + p }

func (s *Server) githubOn() bool {
	if s.Res == nil {
		return false
	}
	for _, n := range s.Res.Names() {
		if strings.HasPrefix(n, "github-") {
			return true
		}
	}
	return false
}

func parseGH(r *http.Request) (ghReq, bool) {
	m := ghRepoPath.FindStringSubmatch(strings.TrimSuffix(r.URL.Path, "/"))
	if m == nil {
		return ghReq{}, false
	}
	return ghReq{m[1], m[2], m[3], m[4]}, true
}

var (
	reDispatch = regexp.MustCompile(`^/actions/workflows/([^/]+)/dispatches$`)
	rePRFiles  = regexp.MustCompile(`^/pulls/(\d+)/files$`)
	reLabels   = regexp.MustCompile(`^/issues/(\d+)/labels(?:/(.+))?$`)
	reRules    = regexp.MustCompile(`^/rules/branches/(.+)$`)
)

// githubBefore answers or refuses a call before the rules see it.
func (s *Server) githubBefore(r *http.Request, body []byte) (resource.Result, bool) {
	q, ok := parseGH(r)
	if !ok || !s.githubOn() {
		return resource.Result{}, false
	}
	g := s.Git.Repo(q.owner, q.repo) // nil: no git checks
	var in map[string]any
	json.Unmarshal(body, &in)
	str := func(k string) string { v, _ := in[k].(string); return v }

	switch {
	case r.Method == http.MethodPost && q.rest == "/pulls" && g != nil:
		for _, f := range []string{"base", "head"} {
			b := str(f)
			if _, after, ok := strings.Cut(b, ":"); ok {
				b = after
			}
			if b == "" {
				continue // the rule answers the missing field
			}
			if _, ok := g.Tip(b); !ok {
				return ghInvalid("PullRequest", f, "invalid"), true
			}
		}
	case r.Method == http.MethodPatch && q.rest == "" && g != nil && str("default_branch") != "":
		if _, ok := g.Tip(str("default_branch")); !ok {
			return ghInvalid("Repository", "default_branch", "invalid"), true
		}
	case r.Method == http.MethodPost && reDispatch.MatchString(q.rest) && g != nil:
		file := reDispatch.FindStringSubmatch(q.rest)[1]
		ref := str("ref")
		if ref == "" {
			ref = g.Default()
		}
		if strings.Contains(file, ".") && !g.HasFile(ref, ".github/workflows/"+file) { // a numeric id cannot be checked
			return resource.Result{Status: 404, Body: map[string]string{"message": "Not Found"}, Rule: "github-glue", Note: "no workflow " + file + " on " + ref}, true
		}
	case r.Method == http.MethodGet && rePRFiles.MatchString(q.rest):
		n := rePRFiles.FindStringSubmatch(q.rest)[1]
		pr, ok := s.Res.Get(q.path("/pulls/" + n))
		if !ok {
			return ghNotFound("no pull " + n), true
		}
		files := []map[string]any{}
		if g != nil {
			base, _ := field(pr, "base", "ref")
			head, _ := field(pr, "head", "ref")
			if f, err := g.Files("refs/heads/"+base, "refs/heads/"+head); err == nil {
				files = f
			}
		}
		return resource.Result{Status: 200, Body: files, Rule: "github-glue", Note: fmt.Sprintf("%d files", len(files))}, true
	case reLabels.MatchString(q.rest):
		return s.ghLabels(r, q, in, body), true
	case r.Method == http.MethodGet && reRules.MatchString(q.rest):
		return s.ghBranchRules(q, reRules.FindStringSubmatch(q.rest)[1], g), true
	}
	return resource.Result{}, false
}

// githubAfter completes what a rule created: real shas on a new PR, the
// generated repo's git contents.
func (s *Server) githubAfter(r *http.Request, body []byte, res *resource.Result) {
	q, ok := parseGH(r)
	if !ok || r.Method != http.MethodPost || res.Status != http.StatusCreated || !s.githubOn() {
		return
	}
	obj, _ := res.Body.(map[string]any)
	switch {
	case q.rest == "/pulls" && obj != nil:
		g := s.Git.Repo(q.owner, q.repo)
		if g == nil {
			return
		}
		set := map[string]any{}
		for _, f := range []string{"head", "base"} {
			side, _ := obj[f].(map[string]any)
			ref, _ := side["ref"].(string)
			if sha, ok := g.Tip(ref); ok && side != nil {
				side["sha"] = sha
				set[f] = side
			}
		}
		n := fmt.Sprint(obj["number"])
		if patched, ok := s.Res.Patch(q.path("/pulls/"+n), set); ok {
			res.Body = patched
		}
	case q.rest == "/generate" && obj != nil && s.Git != nil:
		var in struct {
			Owner, Name        string
			IncludeAllBranches bool `json:"include_all_branches"`
		}
		json.Unmarshal(body, &in)
		if copied, err := s.Git.Generate(q.owner, q.repo, in.Owner, in.Name, in.IncludeAllBranches); err != nil {
			res.Note += "; template copy failed: " + err.Error()
		} else if copied {
			res.Note += "; copied git repo " + q.owner + "/" + q.repo
			if g := s.Git.Repo(in.Owner, in.Name); g != nil {
				repo := q.prefix + "/repos/" + in.Owner + "/" + in.Name
				if patched, ok := s.Res.Patch(repo, map[string]any{"default_branch": g.Default()}); ok {
					res.Body = patched
				}
			}
		}
	}
}

// ghLabels keeps labels on the PR or issue record ("labels": [...]).
func (s *Server) ghLabels(r *http.Request, q ghReq, in map[string]any, body []byte) resource.Result {
	m := reLabels.FindStringSubmatch(q.rest)
	n, one := m[1], m[2]
	key := q.path("/pulls/" + n)
	item, ok := s.Res.Get(key)
	if !ok {
		key = q.path("/issues/" + n)
		if item, ok = s.Res.Get(key); !ok {
			return ghNotFound("no issue or pull " + n)
		}
	}
	names := []string{}
	if cur, _ := item["labels"].([]any); cur != nil {
		for _, l := range cur {
			if lm, _ := l.(map[string]any); lm != nil {
				names = append(names, fmt.Sprint(lm["name"]))
			}
		}
	}
	asked := func() []string { // {"labels": ["a"]}, ["a"] or {"labels": [{"name": "a"}]}
		var raw any = in["labels"]
		if raw == nil {
			var arr []any
			json.Unmarshal(body, &arr)
			raw = arr
		}
		out := []string{}
		list, _ := raw.([]any)
		for _, v := range list {
			switch t := v.(type) {
			case string:
				out = append(out, t)
			case map[string]any:
				out = append(out, fmt.Sprint(t["name"]))
			}
		}
		return out
	}
	switch {
	case r.Method == http.MethodGet && one == "":
	case r.Method == http.MethodPost && one == "":
		for _, a := range asked() {
			if !contains(names, a) {
				names = append(names, a)
			}
		}
	case r.Method == http.MethodPut && one == "":
		names = asked()
	case r.Method == http.MethodDelete && one == "":
		names = nil
	case r.Method == http.MethodDelete:
		if !contains(names, one) {
			return ghNotFound("Label does not exist")
		}
		kept := []string{}
		for _, x := range names {
			if x != one {
				kept = append(kept, x)
			}
		}
		names = kept
	default:
		return resource.Result{Status: 405, Body: map[string]string{"message": "Method Not Allowed"}, Rule: "github-glue"}
	}
	labels := []any{}
	for _, x := range names {
		labels = append(labels, map[string]any{"name": x, "color": "ededed", "default": false,
			"url": "http://" + r.Host + q.path("/labels/"+x)})
	}
	if r.Method != http.MethodGet {
		s.Res.Patch(key, map[string]any{"labels": labels})
	}
	if r.Method == http.MethodDelete && one == "" {
		return resource.Result{Status: 204, Rule: "github-glue", Note: "labels cleared " + key}
	}
	return resource.Result{Status: 200, Body: labels, Rule: "github-glue", Note: fmt.Sprintf("%d labels on %s", len(labels), key)}
}

// ghBranchRules: GitHub's "rules for a branch", from the rulesets rule.
func (s *Server) ghBranchRules(q ghReq, branch string, g *gitrepo.Git) resource.Result {
	def := "main"
	if repo, ok := s.Res.Get(q.path("")); ok {
		if d, _ := repo["default_branch"].(string); d != "" {
			def = d
		}
	}
	if g != nil {
		def = g.Default()
	}
	sets := s.Res.Items("github-rulesets"+ghSuffix(q.prefix), q.path("/rulesets"))
	out := []any{}
	for _, rs := range sets {
		if rs["enforcement"] != "active" || (rs["target"] != nil && rs["target"] != "branch") {
			continue
		}
		inc, exc := refNames(rs, "include"), refNames(rs, "exclude")
		if !refMatch(inc, branch, def) || refMatch(exc, branch, def) {
			continue
		}
		rules, _ := rs["rules"].([]any)
		for _, x := range rules {
			rule, _ := x.(map[string]any)
			if rule == nil {
				continue
			}
			o := map[string]any{"type": rule["type"], "ruleset_source_type": "Repository",
				"ruleset_source": q.owner + "/" + q.repo, "ruleset_id": rs["id"]}
			if p, ok := rule["parameters"]; ok {
				o["parameters"] = p
			}
			out = append(out, o)
		}
	}
	return resource.Result{Status: 200, Body: out, Rule: "github-glue", Note: fmt.Sprintf("%d rules for %s", len(out), branch)}
}

func ghSuffix(prefix string) string {
	if prefix == "" {
		return "-dotcom"
	}
	return ""
}

func refNames(rs map[string]any, k string) []string {
	cond, _ := rs["conditions"].(map[string]any)
	rn, _ := cond["ref_name"].(map[string]any)
	list, _ := rn[k].([]any)
	out := []string{}
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// refMatch: GitHub's ref_name patterns: ~ALL, ~DEFAULT_BRANCH, refs/heads/<glob>.
func refMatch(patterns []string, branch, def string) bool {
	for _, p := range patterns {
		switch p {
		case "~ALL":
			return true
		case "~DEFAULT_BRANCH":
			if branch == def {
				return true
			}
		default:
			glob := strings.TrimPrefix(p, "refs/heads/")
			if ok, _ := path.Match(strings.ReplaceAll(glob, "**", "*"), branch); ok || glob == branch {
				return true
			}
			if strings.HasSuffix(glob, "/**") && strings.HasPrefix(branch, strings.TrimSuffix(glob, "**")) {
				return true
			}
		}
	}
	return false
}

func ghInvalid(res, f, code string) resource.Result {
	return resource.Result{Status: 422, Rule: "github-glue", Note: f + " " + code, Body: map[string]any{
		"message":           "Validation Failed",
		"errors":            []any{map[string]any{"resource": res, "field": f, "code": code}},
		"documentation_url": "https://docs.github.com/rest",
	}}
}

func ghNotFound(note string) resource.Result {
	return resource.Result{Status: 404, Rule: "github-glue", Note: note, Body: map[string]string{"message": "Not Found"}}
}

func field(m map[string]any, a, b string) (string, bool) {
	x, _ := m[a].(map[string]any)
	v, ok := x[b].(string)
	return v, ok
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
