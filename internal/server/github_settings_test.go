package server

import (
	"fmt"
	"testing"
)

// MOCKAPOT-44: items keyed only by a path var (PUT upsert), and a list under
// another path (team PUT under /orgs, listed under /repos).
func TestGitHubUpsertByPath(t *testing.T) {
	for _, P := range []string{"/api/v3", ""} {
		s := githubServer(t)
		R := P + "/repos/example-org/x"
		env := obj(ghCall(t, s, "PUT", R+"/environments/prod", ``, 200)) // GitHub: 200 for create and update
		if env["name"] != "prod" {
			t.Fatalf("%s env: %v", P, env)
		}
		ghCall(t, s, "PUT", R+"/environments/prod", `{}`, 200) // again: same item
		ghCall(t, s, "PUT", R+"/environments/staging", `{}`, 200)
		l := obj(ghCall(t, s, "GET", R+"/environments", "", 200))
		envs := list(l["environments"])
		if l["total_count"] != float64(2) || len(envs) != 2 || obj(envs[0])["name"] != "prod" {
			t.Fatalf("%s envs: %v", P, l)
		}
		ghCall(t, s, "POST", R+"/environments", `{"name":"x"}`, 405)

		ghCall(t, s, "PUT", P+"/orgs/example-org/teams/platform-team/repos/example-org/x", `{"permission":"push"}`, 204)
		teams := list(ghCall(t, s, "GET", R+"/teams", "", 200))
		if len(teams) != 1 || obj(teams[0])["slug"] != "platform-team" || obj(teams[0])["permission"] != "push" {
			t.Fatalf("%s teams: %v", P, teams)
		}
		if n := len(list(ghCall(t, s, "GET", P+"/repos/example-org/other/teams", "", 200))); n != 0 {
			t.Fatalf("%s other repo has %d teams", P, n)
		}
		ghCall(t, s, "DELETE", R+"/environments/staging", "", 204)
		ghCall(t, s, "GET", R+"/environments/staging", "", 404)
	}
}

// MOCKAPOT-45: reviewers, wait timer and branch policy come back as protection_rules.
func TestGitHubEnvironmentProtection(t *testing.T) {
	s := githubServer(t)
	R := "/api/v3/repos/example-org/x"
	env := obj(ghCall(t, s, "PUT", R+"/environments/prod",
		`{"wait_timer":5,"reviewers":[{"type":"Team","id":1}],"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}`, 200))
	got := obj(ghCall(t, s, "GET", R+"/environments/prod", "", 200))
	if fmt.Sprint(env["protection_rules"]) != fmt.Sprint(got["protection_rules"]) {
		t.Fatalf("PUT answer and GET differ: %v / %v", env, got)
	}
	types := map[string]map[string]any{}
	for _, r := range list(got["protection_rules"]) {
		types[obj(r)["type"].(string)] = obj(r)
	}
	if len(types) != 3 || len(list(types["required_reviewers"]["reviewers"])) != 1 || types["wait_timer"]["wait_timer"] != float64(5) {
		t.Fatalf("rules: %v", got["protection_rules"])
	}
	if obj(got["deployment_branch_policy"])["custom_branch_policies"] != true || got["reviewers"] != nil {
		t.Fatalf("env: %v", got)
	}
	// a PUT without reviewers turns them off
	empty := obj(ghCall(t, s, "PUT", R+"/environments/prod", `{}`, 200))
	if v, ok := empty["deployment_branch_policy"]; !ok || v != nil { // same as after a restore from disk
		t.Fatalf("deployment_branch_policy after an empty PUT: %#v", v)
	}
	if n := len(list(obj(ghCall(t, s, "GET", R+"/environments/prod", "", 200))["protection_rules"])); n != 0 {
		t.Fatalf("%d rules after an empty PUT", n)
	}

	ghCall(t, s, "POST", R+"/environments/nope/deployment-branch-policies", `{"name":"main"}`, 404)
	ghCall(t, s, "POST", R+"/environments/prod/deployment-branch-policies", `{"name":"release/*"}`, 200)
	bp := obj(ghCall(t, s, "GET", R+"/environments/prod/deployment-branch-policies", "", 200))
	if bp["total_count"] != float64(1) || obj(list(bp["branch_policies"])[0])["name"] != "release/*" {
		t.Fatalf("branch policies: %v", bp)
	}
}

// MOCKAPOT-46: custom properties upserted by name; org secrets a repo sees.
func TestGitHubPropertiesAndOrgSecrets(t *testing.T) {
	s := githubServer(t)
	R := "/api/v3/repos/example-org/x"
	ghCall(t, s, "POST", "/api/v3/orgs/example-org/repos", `{"name":"x"}`, 201)
	if n := len(list(ghCall(t, s, "GET", R+"/properties/values", "", 200))); n != 0 {
		t.Fatalf("%d properties before any PATCH", n)
	}
	ghCall(t, s, "PATCH", R+"/properties/values", `{"properties":[{"property_name":"CoP","value":"mobile-backend"}]}`, 204)
	ghCall(t, s, "PATCH", R+"/properties/values", `{"properties":[{"property_name":"CoP","value":"other"},{"property_name":"products","value":["Internal"]}]}`, 204)
	props := list(ghCall(t, s, "GET", R+"/properties/values", "", 200))
	if fmt.Sprint(props) != "[map[property_name:CoP value:other] map[property_name:products value:[Internal]]]" {
		t.Fatalf("properties: %v", props)
	}
	ghCall(t, s, "PATCH", R+"/properties/values", `{"properties":[{"property_name":"CoP","value":null}]}`, 204)
	if n := len(list(ghCall(t, s, "GET", R+"/properties/values", "", 200))); n != 1 {
		t.Fatalf("null did not remove CoP: %d left", n)
	}
	ghCall(t, s, "PATCH", R+"/properties/values", `{"nope":1}`, 422)

	x := obj(ghCall(t, s, "GET", R, "", 200))
	ghCall(t, s, "POST", "/api/v3/orgs/example-org/repos", `{"name":"y"}`, 201)
	O := "/api/v3/orgs/example-org/actions"
	ghCall(t, s, "PUT", O+"/secrets/A_KEY", `{"encrypted_value":"x","key_id":"1","visibility":"selected"}`, 201)
	ghCall(t, s, "PUT", O+"/secrets/ALL_KEY", `{"encrypted_value":"x","key_id":"1","visibility":"all"}`, 201)
	seen := func(repo string) string {
		l := obj(ghCall(t, s, "GET", "/api/v3/repos/example-org/"+repo+"/actions/organization-secrets", "", 200))
		names := ""
		for _, it := range list(l["secrets"]) {
			names += obj(it)["name"].(string) + " "
		}
		return names
	}
	if got := seen("x"); got != "ALL_KEY " {
		t.Fatalf("before PUT x sees %q", got)
	}
	ghCall(t, s, "PUT", O+"/secrets/A_KEY/repositories/"+idStr(x["id"]), "", 204)
	if got := seen("x"); got != "A_KEY ALL_KEY " {
		t.Fatalf("x sees %q", got)
	}
	if got := seen("y"); got != "ALL_KEY " {
		t.Fatalf("y sees %q", got)
	}
	repos := obj(ghCall(t, s, "GET", O+"/secrets/A_KEY/repositories", "", 200))
	if repos["total_count"] != float64(1) || obj(list(repos["repositories"])[0])["name"] != "x" {
		t.Fatalf("selected repos: %v", repos)
	}
	ghCall(t, s, "DELETE", O+"/secrets/A_KEY/repositories/"+idStr(x["id"]), "", 204)
	if got := seen("x"); got != "ALL_KEY " {
		t.Fatalf("after DELETE x sees %q", got)
	}
	ghCall(t, s, "PUT", O+"/secrets/NOPE/repositories/1", "", 404)

	ghCall(t, s, "POST", O+"/variables", `{"name":"REGION","value":"eu","visibility":"selected","selected_repository_ids":[`+idStr(x["id"])+`]}`, 201)
	v := obj(ghCall(t, s, "GET", R+"/actions/organization-variables", "", 200))
	if v["total_count"] != float64(1) || obj(list(v["variables"])[0])["value"] != "eu" {
		t.Fatalf("variables: %v", v)
	}
}

// MOCKAPOT-54: answers as GitHub's REST docs give them.
func TestGitHubDocsStatuses(t *testing.T) {
	for _, P := range []string{"/api/v3", ""} {
		s := githubServer(t)
		R := P + "/repos/example-org/x"
		O := P + "/orgs/example-org"
		x := obj(ghCall(t, s, "POST", O+"/repos", `{"name":"x"}`, 201))

		// team PUT: 204 and no body every time; no body keeps the permission (default pull)
		T := O + "/teams/platform-team/repos/example-org/x"
		for _, body := range []string{``, `{"permission":"push"}`, `{"permission":"push"}`, ``} {
			if w := do(s, "PUT", T, body); w.Code != 204 || w.Body.Len() != 0 {
				t.Fatalf("%s team PUT %q: %d %q", P, body, w.Code, w.Body.String())
			}
		}
		if p := obj(list(ghCall(t, s, "GET", R+"/teams", "", 200))[0])["permission"]; p != "push" {
			t.Fatalf("%s a PUT without a body changed the permission to %v", P, p)
		}

		// environment: 200 on create and update; protection_rules ids are integers
		env := obj(ghCall(t, s, "PUT", R+"/environments/prod", `{"wait_timer":5,"reviewers":[{"type":"User","id":1}]}`, 200))
		rules := list(env["protection_rules"])
		if len(rules) != 2 {
			t.Fatalf("%s rules: %v", P, rules)
		}
		for _, r := range rules {
			if _, ok := obj(r)["id"].(float64); !ok {
				t.Fatalf("%s rule id is %T, want a number: %v", P, obj(r)["id"], r)
			}
		}

		// org secret: 201 then 204, no body, no encrypted_value; the ids are read from .../repositories
		S := O + "/actions/secrets/KEY"
		for _, want := range []int{201, 204} {
			if w := do(s, "PUT", S, `{"encrypted_value":"c2VjcmV0","key_id":"1","visibility":"selected"}`); w.Code != want || w.Body.Len() != 0 {
				t.Fatalf("%s secret PUT: %d %q, want %d empty", P, w.Code, w.Body.String(), want)
			}
		}
		ghCall(t, s, "PUT", S+"/repositories/"+idStr(x["id"]), "", 204)
		got := obj(ghCall(t, s, "GET", S, "", 200))
		for _, f := range []string{"encrypted_value", "key_id", "selected_repository_ids"} {
			if hasKey(got, f) {
				t.Fatalf("%s GET secret returns %s: %v", P, f, got)
			}
		}
		if got["selected_repositories_url"] == nil {
			t.Fatalf("%s GET secret has no selected_repositories_url: %v", P, got)
		}
		if l := obj(ghCall(t, s, "GET", O+"/actions/secrets", "", 200)); hasKey(obj(list(l["secrets"])[0]), "selected_repository_ids") {
			t.Fatalf("%s secret list returns selected_repository_ids: %v", P, l)
		}
		if n := obj(ghCall(t, s, "GET", S+"/repositories", "", 200))["total_count"]; n != float64(1) {
			t.Fatalf("%s selected repos: %v", P, n)
		}
		if names := obj(ghCall(t, s, "GET", R+"/actions/organization-secrets", "", 200))["total_count"]; names != float64(1) {
			t.Fatalf("%s the repo does not see the secret it was added to: %v", P, names)
		}

		// org variable: 201 / 204 without body
		if w := do(s, "POST", O+"/actions/variables", `{"name":"REGION","value":"eu"}`); w.Code != 201 || w.Body.Len() != 0 {
			t.Fatalf("%s variable POST: %d %q", P, w.Code, w.Body.String())
		}
		if w := do(s, "PATCH", O+"/actions/variables/REGION", `{"value":"us"}`); w.Code != 204 || w.Body.Len() != 0 {
			t.Fatalf("%s variable PATCH: %d %q", P, w.Code, w.Body.String())
		}
		if v := obj(ghCall(t, s, "GET", O+"/actions/variables/REGION", "", 200)); v["value"] != "us" || hasKey(v, "selected_repository_ids") {
			t.Fatalf("%s variable: %v", P, v)
		}

		// properties of a repo that is not there: 404 (and nothing stored for it)
		ghCall(t, s, "PATCH", P+"/repos/example-org/nope/properties/values", `{"properties":[{"property_name":"a","value":"b"}]}`, 404)
		ghCall(t, s, "PATCH", R+"/properties/values", `{"properties":[{"property_name":"a","value":"b"}]}`, 204)
	}
}
