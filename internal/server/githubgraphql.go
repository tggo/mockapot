package server

// GitHub GraphQL: the one query Backstage's GitHub catalog provider and
// discovery processor send (getOrganizationRepositories in
// plugins/catalog-backend-module-github/src/lib/github.ts):
//
//	query repositories($org: String!, $catalogPathRef: String!, $cursor: String, $repositoriesPageSize: Int!) {
//	  repositoryOwner(login: $org) { login repositories(first: $repositoriesPageSize, after: $cursor) {
//	    nodes { name catalogInfoFile: object(expression: $catalogPathRef) { __typename ... on Blob { id text } }
//	            url isArchived isFork visibility repositoryTopics(first: 100) {...} defaultBranchRef { name } }
//	    pageInfo { hasNextPage endCursor } } } }
//
// It is recognised by its shape (not parsed as GraphQL) and answered from the
// state: repo records of POST /orgs/{o}/repos plus repos only in -git-store.
// catalogInfoFile is the file at the ref ("HEAD:catalog-info.yaml" or
// "main:path") in the git store, null when it is not there. Any other GraphQL
// query is not handled here and falls through to the stubs.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/tggo/mockapot/internal/resource"
)

var (
	reGQLOwner = regexp.MustCompile(`(?:repositoryOwner|organization)\(\s*login:\s*(\$\w+|"[^"]*")\s*\)`)
	reGQLRepos = regexp.MustCompile(`\brepositories\((\s*(?:first|after):[^)]*)\)`) // not the operation name "query repositories($org..."
	reGQLFile  = regexp.MustCompile(`catalogInfoFile:\s*object\(\s*expression:\s*(\$\w+|"[^"]*")\s*\)`)
	reGQLFirst = regexp.MustCompile(`\bfirst:\s*(\$\w+|\d+)`)
	reGQLAfter = regexp.MustCompile(`\bafter:\s*(\$\w+|"[^"]*")`)
)

// gqlArg is a GraphQL argument value: a $variable or a string/number literal.
func gqlArg(tok string, vars map[string]any) any {
	if name, ok := strings.CutPrefix(tok, "$"); ok {
		return vars[name]
	}
	if strings.HasPrefix(tok, `"`) {
		var s string
		json.Unmarshal([]byte(tok), &s)
		return s
	}
	n, _ := strconv.Atoi(tok)
	return float64(n)
}

// gqlRepoQuery reads the repositories query: owner, "ref:path" of the
// catalog file, page size and cursor. ok is false for any other query.
func gqlRepoQuery(body []byte) (owner, ref, file, cursor string, first int, withTotal, ok bool) {
	var in struct {
		Query     string
		Variables map[string]any
	}
	if json.Unmarshal(body, &in) != nil || !strings.Contains(in.Query, "catalogInfoFile") {
		return
	}
	mo, mr, mf := reGQLOwner.FindStringSubmatch(in.Query), reGQLRepos.FindStringSubmatch(in.Query), reGQLFile.FindStringSubmatch(in.Query)
	if mo == nil || mr == nil || mf == nil {
		return
	}
	owner, _ = gqlArg(mo[1], in.Variables).(string)
	pathRef, _ := gqlArg(mf[1], in.Variables).(string)
	ref, file, _ = strings.Cut(pathRef, ":")
	first = 100
	if m := reGQLFirst.FindStringSubmatch(mr[1]); m != nil {
		if n, _ := gqlArg(m[1], in.Variables).(float64); n >= 1 && n < 100 {
			first = int(n)
		}
	}
	if m := reGQLAfter.FindStringSubmatch(mr[1]); m != nil {
		cursor, _ = gqlArg(m[1], in.Variables).(string)
	}
	return owner, ref, file, cursor, first, strings.Contains(in.Query, "totalCount"), owner != ""
}

// githubGraphQL answers the repositories query; ok is false for anything else.
func (s *Server) githubGraphQL(r *http.Request, body []byte) (resource.Result, bool) {
	if r.Method != http.MethodPost || !s.githubOn() {
		return resource.Result{}, false
	}
	if p := strings.TrimSuffix(r.URL.Path, "/"); p != "/graphql" && p != "/api/graphql" {
		return resource.Result{}, false
	}
	owner, ref, file, cursor, first, withTotal, ok := gqlRepoQuery(body)
	if !ok {
		return resource.Result{}, false
	}
	names, records := s.ghOwnerRepos(owner)
	start := 0
	if raw, err := base64.StdEncoding.DecodeString(cursor); err == nil {
		if n, err := strconv.Atoi(strings.TrimPrefix(string(raw), "o:")); err == nil && n > 0 && n <= len(names) {
			start = n
		}
	}
	end := min(start+first, len(names))
	nodes := []any{}
	for _, name := range names[start:end] {
		nodes = append(nodes, s.ghRepoNode(r.Host, owner, name, records[name], ref, file))
	}
	page := map[string]any{"hasNextPage": end < len(names), "endCursor": nil}
	if end > start {
		page["endCursor"] = base64.StdEncoding.EncodeToString([]byte("o:" + strconv.Itoa(end)))
	}
	conn := map[string]any{"nodes": nodes, "pageInfo": page}
	if withTotal {
		conn["totalCount"] = len(names)
	}
	// An owner with no repos gets an empty list, not null: Backstage throws on null.
	data := map[string]any{"repositoryOwner": map[string]any{"login": owner, "repositories": conn}}
	return resource.Result{Status: 200, Rule: "github-graphql", Body: map[string]any{"data": data},
		Note: "repositories of " + owner + " " + strconv.Itoa(start) + "-" + strconv.Itoa(end) + " of " + strconv.Itoa(len(names))}, true
}

// ghOwnerRepos: repo names of the owner (records first in creation order,
// then repos only in the git store, sorted) and the record of each.
func (s *Server) ghOwnerRepos(owner string) ([]string, map[string]map[string]any) {
	records := map[string]map[string]any{}
	names := []string{}
	add := func(name string, rec map[string]any) {
		if _, dup := records[name]; !dup {
			names = append(names, name)
			records[name] = rec
		}
	}
	for _, c := range []struct{ rule, coll string }{
		{"github-repos", "/api/v3/orgs/" + owner + "/repos"},
		{"github-repos-dotcom", "/orgs/" + owner + "/repos"},
	} {
		for _, rec := range s.Res.Items(c.rule, c.coll) {
			if name, _ := rec["name"].(string); name != "" {
				add(name, rec)
			}
		}
	}
	if s.Git != nil {
		var inGit []string
		for _, p := range s.Git.List() {
			if o, n, ok := strings.Cut(strings.TrimSuffix(p, ".git"), "/"); ok && o == owner && !strings.Contains(n, "/") {
				inGit = append(inGit, n)
			}
		}
		sort.Strings(inGit)
		for _, n := range inGit {
			add(n, nil)
		}
	}
	return names, records
}

// ghRepoNode is one RepositoryResponse. rec is nil for a repo that is only in git.
func (s *Server) ghRepoNode(host, owner, name string, rec map[string]any, ref, file string) map[string]any {
	str := func(k, def string) string {
		if v, _ := rec[k].(string); v != "" {
			return v
		}
		return def
	}
	flag := func(k string) bool { v, _ := rec[k].(bool); return v }
	topics := []any{}
	if list, _ := rec["topics"].([]any); list != nil {
		for _, t := range list {
			if n, _ := t.(string); n != "" {
				topics = append(topics, map[string]any{"topic": map[string]any{"name": n}})
			}
		}
	}
	def := str("default_branch", "")
	var catalog any
	if s.Git != nil {
		if g := s.Git.Repo(owner, name); g != nil {
			if def == "" {
				def = g.Default()
			}
			if ref == "" {
				ref = "HEAD" // follows the default branch
			}
			if sha, text, ok := g.Blob(ref, file); ok {
				catalog = map[string]any{"__typename": "Blob", "id": sha, "text": text}
			}
		}
	}
	if def == "" {
		def = "main"
	}
	visibility := strings.ToUpper(str("visibility", "private"))
	return map[string]any{
		"name": name, "url": str("html_url", "http://"+host+"/"+owner+"/"+name),
		"isArchived": flag("archived"), "isFork": flag("fork"), "visibility": visibility,
		"repositoryTopics": map[string]any{"nodes": topics},
		"defaultBranchRef": map[string]any{"name": def},
		"catalogInfoFile":  catalog,
	}
}
