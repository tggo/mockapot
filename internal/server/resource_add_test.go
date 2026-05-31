package server

import (
	"github.com/tggo/mockapot/internal/resource"
	"strings"
	"testing"
)

// A taken rule name is a 409 with a hint, not a silent replace; append adds
// a second route to the same items, replace drops the old rule.
func TestResourceAddByName(t *testing.T) {
	s := setup(t)
	res, err := resource.Open(s.Stubs.Dir())
	must(t, err)
	s.Res = res
	repos := `{"name":"repos","collection":"/orgs/{owner}/repos","item":"/repos/{owner}/{name}","fromBody":{"name":"$.name"}}`
	gen := `{"name":"repos","collection":"/repos/{tpl_owner}/{tpl}/generate","item":"/repos/{owner}/{name}","fromBody":{"owner":"$.owner","name":"$.name"}}`
	if rr := do(s, "POST", "/__admin/resources", repos); rr.Code != 201 {
		t.Fatalf("first: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/__admin/resources", gen); rr.Code != 409 || !strings.Contains(rr.Body.String(), "mode=append") {
		t.Fatalf("taken name: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/__admin/resources?mode=append", repos); rr.Code != 400 {
		t.Fatalf("same routes appended: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/__admin/resources?mode=append", gen); rr.Code != 201 {
		t.Fatalf("append: %d %s", rr.Code, rr.Body.String())
	}
	// both routes work and share items
	if rr := do(s, "POST", "/orgs/acme/repos", `{"name":"a"}`); rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/repos/acme/tpl/generate", `{"owner":"acme","name":"b"}`); rr.Code != 201 {
		t.Fatalf("generate: %d %s", rr.Code, rr.Body.String())
	}
	for _, p := range []string{"/repos/acme/a", "/repos/acme/b"} {
		if rr := do(s, "GET", p, ""); rr.Code != 200 {
			t.Fatalf("GET %s: %d %s", p, rr.Code, rr.Body.String())
		}
	}
	if rr := do(s, "POST", "/__admin/resources?mode=replace", repos); rr.Code != 201 {
		t.Fatalf("replace: %d", rr.Code)
	}
	if n := strings.Count(do(s, "GET", "/__admin/resources", "").Body.String(), `"name": "repos"`); n != 1 {
		t.Fatalf("after replace %d rules named repos", n)
	}
	if rr := do(s, "POST", "/__admin/resources?mode=merge", repos); rr.Code != 400 {
		t.Fatalf("bad mode: %d", rr.Code)
	}
}

// MOCKAPOT-51: a status net/http cannot write is refused when the rule is added,
// not answered with a panic on the first POST.
func TestResourceAddBadStatus(t *testing.T) {
	s := setup(t)
	res, err := resource.Open(s.Stubs.Dir())
	must(t, err)
	s.Res = res
	rule := `{"name":"bad","collection":"/c","item":"/c/{seq}","createStatus":1000}`
	if rr := do(s, "POST", "/__admin/resources", rule); rr.Code != 400 || !strings.Contains(rr.Body.String(), "createStatus") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/c", `{}`); rr.Code == 201 {
		t.Fatalf("the refused rule answers: %d", rr.Code)
	}
}
