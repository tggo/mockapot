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
	// [1] alias (optional), [2] field asked (repositoryOwner or organization), [3] login
	reGQLOwner = regexp.MustCompile(`(?:(\w+)\s*:\s*)?\b(repositoryOwner|organization)\(\s*login:\s*(\$\w+|"[^"]*")\s*\)`)
	// arguments in any order; needs first: or after: so it is not the operation name "query repositories($org..."
	reGQLRepos = regexp.MustCompile(`\brepositories\(([^)]*\b(?:first|after)\s*:[^)]*)\)`)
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

// gqlRepoReq is the repositories query as read from the request.
type gqlRepoReq struct {
	owner, ref, file string
	key              string // response key of the owner: its alias, else repositoryOwner/organization
	cursor           string
	first            int
	badFirst         bool // first: given but not 1..100
	withTotal        bool
}

// gqlRepoQuery reads the repositories query. ok is false for any other query.
func gqlRepoQuery(body []byte) (q gqlRepoReq, ok bool) {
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
	q.owner, _ = gqlArg(mo[3], in.Variables).(string)
	q.key = mo[2]
	if mo[1] != "" {
		q.key = mo[1]
	}
	pathRef, _ := gqlArg(mf[1], in.Variables).(string)
	q.ref, q.file, _ = strings.Cut(pathRef, ":")
	q.first = 100
	if m := reGQLFirst.FindStringSubmatch(mr[1]); m != nil {
		n, _ := gqlArg(m[1], in.Variables).(float64)
		q.first = int(n)
		q.badFirst = n < 1 || n > 100
	}
	if m := reGQLAfter.FindStringSubmatch(mr[1]); m != nil {
		q.cursor, _ = gqlArg(m[1], in.Variables).(string)
	}
	q.withTotal = strings.Contains(in.Query, "totalCount")
	return q, q.owner != ""
}

// gqlError is how GitHub answers a bad argument: HTTP 200 with errors.
func gqlError(msg string) resource.Result {
	return resource.Result{Status: 200, Rule: "github-graphql", Note: "error: " + msg,
		Body: map[string]any{"errors": []any{map[string]any{"message": msg}}}}
}

// gqlCursor decodes an endCursor ("o:<n>" in base64) to the offset it names.
func gqlCursor(cursor string, total int) (int, bool) {
	raw, err := base64.StdEncoding.DecodeString(cursor)
	rest, found := strings.CutPrefix(string(raw), "o:")
	n, err2 := strconv.Atoi(rest)
	if err != nil || !found || err2 != nil || n < 0 || n > total {
		return 0, false
	}
	return n, true
}

// githubGraphQL answers the repositories query; ok is false for anything else.
func (s *Server) githubGraphQL(r *http.Request, body []byte) (resource.Result, bool) {
	if r.Method != http.MethodPost || !s.githubOn() {
		return resource.Result{}, false
	}
	if p := strings.TrimSuffix(r.URL.Path, "/"); p != "/graphql" && p != "/api/graphql" {
		return resource.Result{}, false
	}
	q, ok := gqlRepoQuery(body)
	if !ok {
		return resource.Result{}, false
	}
	owner, ref, file, first, withTotal := q.owner, q.ref, q.file, q.first, q.withTotal
	if q.badFirst {
		return gqlError("Argument 'first' on Field 'repositories' must be between 1 and 100"), true
	}
	names, records := s.ghOwnerRepos(owner)
	start := 0
	if q.cursor != "" {
		n, ok := gqlCursor(q.cursor, len(names))
		if !ok {
			return gqlError("`" + q.cursor + "` does not appear to be a valid cursor."), true
		}
		start = n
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
	data := map[string]any{q.key: map[string]any{"login": owner, "repositories": conn}}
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
			head := g.Default() // also points an unborn HEAD at the first pushed branch
			if def == "" {
				def = head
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
