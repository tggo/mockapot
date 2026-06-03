package server

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The query as Backstage sends it (getOrganizationRepositories), with the
// variables of GithubEntityProvider.
const backstageRepoQuery = `
    query repositories($org: String!, $catalogPathRef: String!, $cursor: String, $repositoriesPageSize: Int!) {
      repositoryOwner(login: $org) {
        login
        repositories(first: $repositoriesPageSize, after: $cursor) {
          nodes {
            name
            catalogInfoFile: object(expression: $catalogPathRef) {
              __typename
              ... on Blob {
                id
                text
              }
            }
            url
            isArchived
            isFork
            visibility
            repositoryTopics(first: 100) {
              nodes {
                ... on RepositoryTopic {
                  topic {
                    name
                  }
                }
              }
            }
            defaultBranchRef {
              name
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
        }
      }
    }`

func gqlBody(t *testing.T, query string, vars map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	must(t, err)
	return string(b)
}

// gqlRepos sends the query and returns the repositories connection.
func gqlRepos(t *testing.T, s *Server, path, owner, pathRef, cursor string, size int) map[string]any {
	t.Helper()
	vars := map[string]any{"org": owner, "catalogPathRef": pathRef, "repositoriesPageSize": size, "cursor": nil}
	if cursor != "" {
		vars["cursor"] = cursor
	}
	got := obj(ghCall(t, s, "POST", path, gqlBody(t, backstageRepoQuery, vars), 200))
	return obj(obj(obj(got["data"])["repositoryOwner"])["repositories"])
}

func nodeByName(t *testing.T, conn map[string]any, name string) map[string]any {
	t.Helper()
	for _, n := range list(conn["nodes"]) {
		if obj(n)["name"] == name {
			return obj(n)
		}
	}
	t.Fatalf("no %s in %v", name, conn["nodes"])
	return nil
}

// MOCKAPOT-53: repos pushed to the git store (or created by POST) are what
// the Backstage GitHub provider discovers; the catalog file comes from git.
func TestGitHubGraphQLRepositories(t *testing.T) {
	s, root := githubGitServer(t)
	seedRepo(t, root, "mock-org", "a") // main: README.md, workflow
	// a gets catalog-info.yaml on main; b has none; c is only in git
	wt := t.TempDir()
	gitRun(t, wt, "clone", "-q", filepath.Join(root, "mock-org", "a.git"), ".")
	must(t, os.WriteFile(filepath.Join(wt, "catalog-info.yaml"), []byte("kind: Component\nmetadata:\n  name: a\n"), 0o644))
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "commit", "-q", "-m", "catalog")
	gitRun(t, wt, "push", "-q", "origin", "HEAD:main")
	seedRepo(t, root, "mock-org", "b")
	seedRepo(t, root, "mock-org", "c")
	ghCall(t, s, "POST", "/api/v3/orgs/mock-org/repos", `{"name":"a"}`, 201)
	ghCall(t, s, "PATCH", "/api/v3/repos/mock-org/a", `{"visibility":"public","topics":["go","svc"],"archived":true}`, 200)
	ghCall(t, s, "POST", "/api/v3/orgs/mock-org/repos", `{"name":"b"}`, 201)

	for _, path := range []string{"/api/graphql", "/graphql"} {
		conn := gqlRepos(t, s, path, "mock-org", "HEAD:catalog-info.yaml", "", 25)
		if len(list(conn["nodes"])) != 3 || obj(conn["pageInfo"])["hasNextPage"] != false {
			t.Fatalf("%s: %v", path, conn)
		}
		a := nodeByName(t, conn, "a")
		f := obj(a["catalogInfoFile"])
		if f["__typename"] != "Blob" || f["text"] != "kind: Component\nmetadata:\n  name: a\n" || len(f["id"].(string)) != 40 {
			t.Errorf("a file: %v", a["catalogInfoFile"])
		}
		if a["defaultBranchRef"].(map[string]any)["name"] != "main" || a["visibility"] != "PUBLIC" || a["isFork"] != false {
			t.Errorf("a: %v", a)
		}
		topics := list(obj(a["repositoryTopics"])["nodes"])
		if len(topics) != 2 || obj(obj(topics[1])["topic"])["name"] != "svc" || a["isArchived"] != true {
			t.Errorf("a topics/archived: %v", a)
		}
		if nodeByName(t, conn, "b")["catalogInfoFile"] != nil || nodeByName(t, conn, "c")["catalogInfoFile"] != nil {
			t.Errorf("b and c have no catalog file: %v", conn["nodes"])
		}
		if u := nodeByName(t, conn, "c")["url"]; !strings.HasSuffix(u.(string), "/mock-org/c") {
			t.Errorf("c url: %v", u)
		}
	}

	// a branch ref instead of HEAD; a file that is not there; a ref that is not
	feature := gqlRepos(t, s, "/api/graphql", "mock-org", "feature/x:main.tf", "", 25)
	if obj(nodeByName(t, feature, "a")["catalogInfoFile"])["text"] != "a\nb\n" || nodeByName(t, feature, "b")["catalogInfoFile"] == nil {
		t.Errorf("feature/x:main.tf: %v", feature["nodes"])
	}
	nope := gqlRepos(t, s, "/api/graphql", "mock-org", "nope:catalog-info.yaml", "", 25)
	if nodeByName(t, nope, "a")["catalogInfoFile"] != nil {
		t.Errorf("unknown ref: %v", nope["nodes"])
	}
}

// HEAD follows the default branch: after PATCH default_branch the catalog
// file is read from there.
func TestGitHubGraphQLHeadFollowsDefaultBranch(t *testing.T) {
	s, root := githubGitServer(t)
	seedRepo(t, root, "mock-org", "a") // feature/x has main.tf, main does not
	ghCall(t, s, "POST", "/api/v3/orgs/mock-org/repos", `{"name":"a"}`, 201)
	if gqlRepos(t, s, "/graphql", "mock-org", "HEAD:main.tf", "", 25)["nodes"].([]any)[0].(map[string]any)["catalogInfoFile"] != nil {
		t.Fatal("main has no main.tf")
	}
	ghCall(t, s, "PATCH", "/api/v3/repos/mock-org/a", `{"default_branch":"feature/x"}`, 200)
	n := list(gqlRepos(t, s, "/graphql", "mock-org", "HEAD:main.tf", "", 25)["nodes"])[0].(map[string]any)
	if obj(n["catalogInfoFile"])["text"] != "a\nb\n" || obj(n["defaultBranchRef"])["name"] != "feature/x" {
		t.Errorf("after PATCH: %v", n)
	}
}

func TestGitHubGraphQLPaging(t *testing.T) {
	s := githubServer(t)
	for _, n := range []string{"r1", "r2", "r3"} {
		ghCall(t, s, "POST", "/orgs/mock-org/repos", `{"name":"`+n+`"}`, 201)
	}
	var seen []string
	cursor := ""
	for page := 0; page < 5; page++ {
		conn := gqlRepos(t, s, "/graphql", "mock-org", "HEAD:catalog-info.yaml", cursor, 2)
		for _, n := range list(conn["nodes"]) {
			seen = append(seen, obj(n)["name"].(string))
		}
		pi := obj(conn["pageInfo"])
		if pi["hasNextPage"] == false {
			if page != 1 {
				t.Errorf("last page is %d, want 1", page)
			}
			break
		}
		cursor = pi["endCursor"].(string)
	}
	if strings.Join(seen, ",") != "r1,r2,r3" {
		t.Errorf("seen %v", seen)
	}
	// totalCount only when asked
	q := strings.Replace(backstageRepoQuery, "nodes {\n            name", "totalCount nodes {\n            name", 1)
	got := obj(ghCall(t, s, "POST", "/graphql", gqlBody(t, q, map[string]any{"org": "mock-org", "catalogPathRef": "HEAD:x.yaml", "repositoriesPageSize": 1}), 200))
	if obj(obj(obj(got["data"])["repositoryOwner"])["repositories"])["totalCount"] != float64(3) {
		t.Errorf("totalCount: %v", got)
	}
}

// An owner nobody created: an empty connection, which Backstage reads as no
// repositories (null would make it throw).
func TestGitHubGraphQLUnknownOwner(t *testing.T) {
	s := githubServer(t)
	conn := gqlRepos(t, s, "/api/graphql", "nobody", "HEAD:catalog-info.yaml", "", 25)
	if len(list(conn["nodes"])) != 0 || obj(conn["pageInfo"])["hasNextPage"] != false || obj(conn["pageInfo"])["endCursor"] != nil {
		t.Errorf("unknown owner: %v", conn)
	}
}

// Another GraphQL query is not handled: the preset's fallback stub answers.
func TestGitHubGraphQLOtherQueryStaysStub(t *testing.T) {
	s := githubServer(t)
	ghCall(t, s, "POST", "/orgs/mock-org/repos", `{"name":"a"}`, 201)
	body := gqlBody(t, `query GetRef($o: String!) { repository(owner: $o, name: "a") { ref(qualifiedName: "main") { name } } }`, map[string]any{"o": "mock-org"})
	for _, path := range []string{"/graphql", "/api/graphql"} {
		w := do(s, "POST", path, body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"ref":null`) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if e := s.Journal.List("", 1)[0]; e.Source != "stub" {
		t.Errorf("source %q", e.Source)
	}
	if _, ok := gqlRepoQuery([]byte(`{"query":"{ viewer { login } }"}`)); ok {
		t.Error("viewer query recognised")
	}
}

func FuzzGQLRepoQuery(f *testing.F) {
	f.Add([]byte(gqlBodyF(backstageRepoQuery)))
	f.Add([]byte(`{"query":"{ repositoryOwner(login: \"o\") { repositories(first: 3, after: \"x\") { totalCount nodes { catalogInfoFile: object(expression: \"main:a\") { id } } } } }"}`))
	f.Add([]byte(`{`))
	f.Fuzz(func(t *testing.T, body []byte) { gqlRepoQuery(body) })
}

func gqlBodyF(q string) string {
	b, _ := json.Marshal(map[string]any{"query": q, "variables": map[string]any{"org": "o", "catalogPathRef": "HEAD:c.yaml", "repositoriesPageSize": 5}})
	return string(b)
}

// First push went to "trunk" only: the bare repo's HEAD is still unborn on
// main, but the default branch and HEAD:catalog-info.yaml must follow trunk.
func TestGitHubGraphQLTrunkOnlyPush(t *testing.T) {
	s, root := githubGitServer(t)
	bare := filepath.Join(root, "mock-org", "svc.git")
	must(t, os.MkdirAll(filepath.Dir(bare), 0o755))
	gitRun(t, root, "init", "--bare", "-q", "-b", "main", bare)
	wt := t.TempDir()
	gitRun(t, wt, "init", "-q", "-b", "trunk")
	must(t, os.WriteFile(filepath.Join(wt, "catalog-info.yaml"), []byte("kind: Component\n"), 0o644))
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "commit", "-q", "-m", "init")
	gitRun(t, wt, "push", "-q", bare, "trunk")

	n := list(gqlRepos(t, s, "/graphql", "mock-org", "HEAD:catalog-info.yaml", "", 25)["nodes"])[0].(map[string]any)
	if obj(n["defaultBranchRef"])["name"] != "trunk" {
		t.Errorf("defaultBranchRef: %v", n)
	}
	if obj(n["catalogInfoFile"])["text"] != "kind: Component\n" {
		t.Errorf("catalogInfoFile: %v", n)
	}
}

// organization(login:) answers under "organization" (or its alias), and the
// arguments of repositories() may come in any order.
func TestGitHubGraphQLOrganizationFormAnyArgOrder(t *testing.T) {
	s := githubServer(t)
	ghCall(t, s, "POST", "/orgs/mock-org/repos", `{"name":"a"}`, 201)
	for _, c := range []struct{ field, key string }{
		{`organization(login: "mock-org")`, "organization"},
		{`repositoryOwner(login: "mock-org")`, "repositoryOwner"},
		{`org: organization(login: "mock-org")`, "org"},
	} {
		q := `query { ` + c.field + ` { repositories(orderBy: {field: NAME, direction: ASC}, first: 1) {
			nodes { name catalogInfoFile: object(expression: "HEAD:catalog-info.yaml") { __typename } }
			pageInfo { hasNextPage endCursor } } } }`
		w := do(s, "POST", "/graphql", gqlBody(t, q, nil))
		var got map[string]any
		must(t, json.Unmarshal(w.Body.Bytes(), &got))
		repos := obj(obj(obj(got["data"])[c.key])["repositories"])
		if len(list(repos["nodes"])) != 1 || obj(list(repos["nodes"])[0])["name"] != "a" {
			t.Errorf("%s: %s", c.field, w.Body.String())
		}
		if e := s.Journal.List("", 1)[0]; e.Source == "stub" {
			t.Errorf("%s: fell to the stub", c.field)
		}
	}
}

// A bad cursor or page size is a GraphQL error (HTTP 200), not page one.
func TestGitHubGraphQLBadArguments(t *testing.T) {
	s := githubServer(t)
	ghCall(t, s, "POST", "/orgs/mock-org/repos", `{"name":"a"}`, 201)
	enc := func(x string) string { return base64.StdEncoding.EncodeToString([]byte(x)) }
	for name, c := range map[string]struct {
		cursor string
		size   int
	}{
		"not base64":   {"%%%", 25},
		"no prefix":    {enc("1"), 25},
		"negative":     {enc("o:-1"), 25},
		"out of range": {enc("o:99"), 25},
		"first zero":   {"", 0},
		"first 101":    {"", 101},
	} {
		vars := map[string]any{"org": "mock-org", "catalogPathRef": "HEAD:x.yaml", "repositoriesPageSize": c.size, "cursor": nil}
		if c.cursor != "" {
			vars["cursor"] = c.cursor
		}
		got := obj(ghCall(t, s, "POST", "/graphql", gqlBody(t, backstageRepoQuery, vars), 200))
		errs, _ := got["errors"].([]any)
		if len(errs) != 1 || obj(errs[0])["message"] == "" || got["data"] != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
}
