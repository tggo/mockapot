package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func doAccept(s *Server, path, accept string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", path, nil)
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	s.ServeHTTP(w, r)
	return w
}

// MOCKAPOT-52 gap 1: git/trees from the pushed repo, flat and recursive.
func TestGitHubTreesFromGit(t *testing.T) {
	s, root := githubGitServer(t)
	mainSHA, _ := seedRepo(t, root, "acme", "infra")
	for _, P := range []string{"", "/api/v3"} {
		R := P + "/repos/acme/infra/git/trees/"
		flat := obj(ghCall(t, s, "GET", R+"main", "", 200))
		paths := map[string]map[string]any{}
		for _, e := range list(flat["tree"]) {
			paths[obj(e)["path"].(string)] = obj(e)
		}
		if len(paths) != 2 || paths["README.md"] == nil || paths[".github"]["type"] != "tree" {
			t.Fatalf("top level only: %v", paths)
		}
		if paths["README.md"]["size"] != float64(3) || paths["README.md"]["type"] != "blob" || paths["README.md"]["mode"] != "100644" {
			t.Fatalf("blob entry: %v", paths["README.md"])
		}
		if _, has := paths[".github"]["size"]; has || flat["truncated"] != false || flat["sha"] == mainSHA {
			t.Fatalf("tree entry has no size; sha is the tree's: %v", flat)
		}
		rec := obj(ghCall(t, s, "GET", R+"main?recursive=1", "", 200))
		got := []string{}
		for _, e := range list(rec["tree"]) {
			got = append(got, obj(e)["path"].(string))
		}
		if strings.Join(got, ",") != ".github,.github/workflows,.github/workflows/bootstrap.yml,README.md" {
			t.Fatalf("recursive: %v", got)
		}
	}
	R := "/repos/acme/infra/git/trees/"
	ghCall(t, s, "GET", R+"feature/x?recursive=1", "", 200) // branch with a slash
	ghCall(t, s, "GET", R+mainSHA+"?recursive=1", "", 200)  // commit sha
	ghCall(t, s, "GET", R+"nope?recursive=1", "", 404)
	ghCall(t, s, "GET", "/repos/acme/never/git/trees/main", "", 404) // not pushed: falls through, nothing answers
}

// MOCKAPOT-52 gap 2: raw Accept returns the bytes; directories stay JSON.
func TestGitHubContentsRaw(t *testing.T) {
	s, root := githubGitServer(t)
	seedRepo(t, root, "acme", "infra")
	for _, acc := range []string{"application/vnd.github.raw", "application/vnd.github.v3.raw", "application/vnd.github.raw+json", "text/html, application/vnd.github.raw; q=0.9"} {
		w := doAccept(s, "/api/v3/repos/acme/infra/contents/README.md?ref=main", acc)
		if w.Code != 200 || w.Body.String() != "hi\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/vnd.github.raw") {
			t.Fatalf("%q: %d %q %q", acc, w.Code, w.Body.String(), w.Header().Get("Content-Type"))
		}
	}
	for _, acc := range []string{"", "application/vnd.github+json", "application/vnd.github.object"} {
		w := doAccept(s, "/repos/acme/infra/contents/README.md", acc)
		if obj(ghCallBody(t, w))["encoding"] != "base64" {
			t.Fatalf("%q must stay JSON: %s", acc, w.Body.String())
		}
	}
	w := doAccept(s, "/repos/acme/infra/contents/.github", "application/vnd.github.raw")
	if len(list(ghCallBody(t, w))) != 1 {
		t.Fatalf("directory stays a JSON listing: %s", w.Body.String())
	}
	if w := doAccept(s, "/repos/acme/infra/contents/missing", "application/vnd.github.raw"); w.Code != 404 {
		t.Fatalf("missing file: %d", w.Code)
	}
}

// MOCKAPOT-52 gap 3: a repo that was never pushed is not the git handler's;
// stubs and rules answer, and a pushed repo keeps its own answers.
func TestGitStoreFallsThroughForUnpushedRepo(t *testing.T) {
	s, root := githubGitServer(t)
	seedRepo(t, root, "acme", "infra")
	addStub(t, s, `{"request":{"method":"GET","urlPath":"/repos/other-org/other/contents/x.yaml"},"response":{"body":"kind: stub\n"}}`)
	for _, path := range []string{
		"/repos/other-org/other/contents/x.yaml",
		"/repos/other-org/other/branches",
		"/repos/other-org/other/commits",
		"/repos/other-org/other/compare/a...b",
	} {
		w := do(s, "GET", path, "")
		if strings.Contains(w.Body.String(), "no repo") {
			t.Fatalf("%s: git answered for an unpushed repo: %s", path, w.Body.String())
		}
	}
	if got := do(s, "GET", "/repos/other-org/other/contents/x.yaml", "").Body.String(); got != "kind: stub\n" {
		t.Fatalf("stub must answer: %q", got)
	}
	// the pushed repo is still the git handler's, validation included
	ghCall(t, s, "GET", "/repos/acme/infra/contents/nope.txt", "", 404)
	ghCall(t, s, "POST", "/repos/acme/infra/pulls", `{"head":"feature/x","base":"nope"}`, 422)
}

func ghCallBody(t *testing.T, w *httptest.ResponseRecorder) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, w.Body.String())
	}
	return v
}
