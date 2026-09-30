package server

import (
	"encoding/json"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/resource"
	"github.com/tggo/mockapot/internal/stub"
)

func githubServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	_, err := preset.Apply("github", dir, false)
	must(t, err)
	stubs, err := stub.Open(dir)
	must(t, err)
	res, err := resource.Open(dir)
	must(t, err)
	jr, _ := journal.New(100, "")
	s := &Server{Stubs: stubs, Res: res, Journal: jr}
	s.Init(false, "")
	return s
}

// call returns the decoded answer (object or list) after checking the status.
func ghCall(t *testing.T, s *Server, method, path, body string, want int) any {
	t.Helper()
	w := do(s, method, path, body)
	if w.Code != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	var v any
	json.Unmarshal(w.Body.Bytes(), &v)
	return v
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func list(v any) []any         { l, _ := v.([]any); return l }

// MOCKAPOT-41: merge, close, state filter, pagination, reviews.
func TestGitHubPullLifecycle(t *testing.T) {
	for _, P := range []string{"/api/v3", ""} {
		s := githubServer(t)
		R := P + "/repos/betterme-dev/terraform"
		for i := 0; i < 3; i++ {
			ghCall(t, s, "POST", R+"/pulls", `{"head":"f`+string(rune('a'+i))+`","base":"main","title":"t"}`, 201)
		}
		ghCall(t, s, "GET", R+"/pulls/1/merge", "", 404)
		m := obj(ghCall(t, s, "PUT", R+"/pulls/1/merge", `{}`, 200))
		if m["merged"] != true || len(m["sha"].(string)) != 40 {
			t.Fatalf("merge answer: %v", m)
		}
		ghCall(t, s, "GET", R+"/pulls/1/merge", "", 204)
		pr := obj(ghCall(t, s, "GET", R+"/pulls/1", "", 200))
		if pr["state"] != "closed" || pr["merged"] != true || pr["merged_at"] == nil || pr["merge_commit_sha"] != m["sha"] {
			t.Fatalf("merged PR: %v", pr)
		}
		ghCall(t, s, "PUT", R+"/pulls/1/merge", `{}`, 405)
		// PATCH close sets closed_at, reopen clears it
		if pr := obj(ghCall(t, s, "PATCH", R+"/pulls/2", `{"state":"closed"}`, 200)); pr["closed_at"] == nil || pr["merged"] != false {
			t.Fatalf("closed PR: %v", pr)
		}
		if n := len(list(ghCall(t, s, "GET", R+"/pulls", "", 200))); n != 1 {
			t.Fatalf("default list is open only: %d", n)
		}
		if n := len(list(ghCall(t, s, "GET", R+"/pulls?state=closed", "", 200))); n != 2 {
			t.Fatalf("closed: %d", n)
		}
		if n := len(list(ghCall(t, s, "GET", R+"/pulls?state=all&per_page=2", "", 200))); n != 2 {
			t.Fatalf("per_page: %d", n)
		}
		if n := len(list(ghCall(t, s, "GET", R+"/pulls?state=all&per_page=2&page=2", "", 200))); n != 1 {
			t.Fatalf("page 2: %d", n)
		}
		if pr := obj(ghCall(t, s, "PATCH", R+"/pulls/2", `{"state":"open"}`, 200)); pr["closed_at"] != nil {
			t.Fatalf("reopened PR keeps closed_at: %v", pr)
		}
		// reviews
		rv := obj(ghCall(t, s, "POST", R+"/pulls/1/reviews", `{"event":"APPROVE","body":"lgtm"}`, 200))
		if rv["state"] != "APPROVED" || rv["body"] != "lgtm" {
			t.Fatalf("review: %v", rv)
		}
		ghCall(t, s, "POST", R+"/pulls/1/reviews", `{"event":"REQUEST_CHANGES"}`, 200)
		rs := list(ghCall(t, s, "GET", R+"/pulls/1/reviews", "", 200))
		if len(rs) != 2 || obj(rs[0])["state"] != "APPROVED" || obj(rs[1])["state"] != "CHANGES_REQUESTED" || obj(obj(rs[0])["user"])["login"] != "mockapot" {
			t.Fatalf("reviews: %v", rs)
		}
		ghCall(t, s, "POST", R+"/pulls/99/reviews", `{"event":"APPROVE"}`, 404)
	}
}

// MOCKAPOT-42: dispatch creates a run; list envelope; state moves; approve.
func TestGitHubActionsRuns(t *testing.T) {
	for _, P := range []string{"/api/v3", ""} {
		s := githubServer(t)
		R := P + "/repos/betterme-dev/backend-x"
		if w := do(s, "POST", R+"/actions/workflows/bootstrap.yml/dispatches", `{"ref":"main"}`); w.Code != 204 || w.Body.Len() != 0 {
			t.Fatalf("dispatch: %d %q", w.Code, w.Body.String())
		}
		l := obj(ghCall(t, s, "GET", R+"/actions/runs", "", 200))
		runs := list(l["workflow_runs"])
		if l["total_count"] != float64(1) || len(runs) != 1 {
			t.Fatalf("runs: %v", l)
		}
		run := obj(runs[0])
		if run["name"] != "Bootstrap" || run["status"] != "queued" || run["head_branch"] != "main" || run["path"] != ".github/workflows/bootstrap.yml" {
			t.Fatalf("run: %v", run)
		}
		ghCall(t, s, "POST", R+"/actions/workflows/deploy-prod.yml/dispatches", `{"ref":"main"}`, 204)
		if w := obj(ghCall(t, s, "GET", R+"/actions/workflows/bootstrap.yml/runs", "", 200)); w["total_count"] != float64(1) {
			t.Fatalf("per workflow: %v", w)
		}
		l = obj(ghCall(t, s, "GET", R+"/actions/runs", "", 200))
		if first := obj(list(l["workflow_runs"])[0]); first["name"] != "Deploy prod" || first["id"] != float64(2) {
			t.Fatalf("newest first: %v", first)
		}
		// the simulation moves the run along with PATCH
		ghCall(t, s, "PATCH", R+"/actions/runs/1", `{"status":"completed","conclusion":"success"}`, 200)
		if n := obj(ghCall(t, s, "GET", R+"/actions/runs?status=completed", "", 200))["total_count"]; n != float64(1) {
			t.Fatalf("status filter: %v", n)
		}
		// approval of a waiting prod run
		ghCall(t, s, "POST", R+"/actions/runs/2/pending_deployments", `{"state":"approved","environment_ids":[1]}`, 422)
		ghCall(t, s, "PATCH", R+"/actions/runs/2", `{"status":"waiting","pending_deployments":[{"environment":{"name":"prod"}}]}`, 200)
		if p := list(ghCall(t, s, "GET", R+"/actions/runs/2/pending_deployments", "", 200)); len(p) != 1 {
			t.Fatalf("pending: %v", p)
		}
		ghCall(t, s, "POST", R+"/actions/runs/2/pending_deployments", `{"state":"approved","environment_ids":[1]}`, 200)
		if r := obj(ghCall(t, s, "GET", R+"/actions/runs/2", "", 200)); r["status"] != "in_progress" {
			t.Fatalf("approved run: %v", r)
		}
		if j := obj(ghCall(t, s, "GET", R+"/actions/runs/2/jobs", "", 200)); j["total_count"] != float64(0) {
			t.Fatalf("jobs: %v", j)
		}
		ghCall(t, s, "POST", R+"/actions/runs/2/cancel", "", 202)
		if r := obj(ghCall(t, s, "GET", R+"/actions/runs/2", "", 200)); r["conclusion"] != "cancelled" {
			t.Fatalf("cancelled: %v", r)
		}
		ghCall(t, s, "GET", R+"/actions/runs/9/jobs", "", 404)
	}
}

// MOCKAPOT-43: deployments with statuses and an environment filter; check
// runs bound to a sha.
func TestGitHubDeploymentsAndChecks(t *testing.T) {
	for _, P := range []string{"/api/v3", ""} {
		s := githubServer(t)
		R := P + "/repos/betterme-dev/backend-x"
		ghCall(t, s, "POST", R+"/deployments", `{"ref":"main","environment":"prod"}`, 201)
		ghCall(t, s, "POST", R+"/deployments", `{"ref":"main","environment":"staging"}`, 201)
		ghCall(t, s, "POST", R+"/deployments/1/statuses", `{"state":"in_progress"}`, 201)
		ghCall(t, s, "POST", R+"/deployments/1/statuses", `{"state":"success","environment":"prod"}`, 201)
		ghCall(t, s, "POST", R+"/deployments/7/statuses", `{"state":"success"}`, 404)
		d := list(ghCall(t, s, "GET", R+"/deployments?environment=prod", "", 200))
		if len(d) != 1 || obj(d[0])["environment"] != "prod" {
			t.Fatalf("deployments: %v", d)
		}
		st := list(ghCall(t, s, "GET", R+"/deployments/1/statuses", "", 200))
		if len(st) != 2 || obj(st[0])["state"] != "success" {
			t.Fatalf("statuses (newest first): %v", st)
		}
		pr := obj(ghCall(t, s, "POST", R+"/pulls", `{"head":"f","base":"main"}`, 201))
		sha := obj(pr["head"])["sha"].(string)
		ghCall(t, s, "POST", R+"/check-runs", `{"name":"build","head_sha":"`+sha+`","status":"completed","conclusion":"success"}`, 201)
		ghCall(t, s, "POST", R+"/check-runs", `{"name":"lint","head_sha":"other"}`, 201)
		c := obj(ghCall(t, s, "GET", R+"/commits/"+sha+"/check-runs", "", 200))
		if c["total_count"] != float64(1) || obj(list(c["check_runs"])[0])["conclusion"] != "success" {
			t.Fatalf("check runs for sha: %v", c)
		}
		if cr := obj(ghCall(t, s, "PATCH", R+"/check-runs/2", `{"status":"completed","conclusion":"failure"}`, 200)); cr["completed_at"] == nil {
			t.Fatalf("completed check run: %v", cr)
		}
	}
}
