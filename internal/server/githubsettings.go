package server

// GitHub repo settings that are state the rules alone cannot shape:
//
//	PUT   .../environments/{env}                      reviewers, wait_timer and deployment_branch_policy
//	                                                  become protection_rules, as GitHub answers them
//	GET|PATCH .../properties/values                   custom property values, upserted by property_name
//	GET   .../actions/organization-secrets|variables  the org secrets/variables this repo sees
//	GET|PUT|DELETE /orgs/{o}/actions/{secrets|variables}/{name}/repositories[/{id}]
//	                                                  which repos a "selected" secret/variable is for
//
// Org secrets and variables themselves are rules (github-org-secrets,
// github-org-variables); a repo sees one whose visibility is "all", or
// "private" when the repo is private, or "selected" with the repo's id in
// selected_repository_ids.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/tggo/mockapot/internal/resource"
)

var (
	reEnv         = regexp.MustCompile(`^/environments/([^/]+)$`)
	reOrgSecrets  = regexp.MustCompile(`^/actions/organization-(secrets|variables)$`)
	reOrgTeamRepo = regexp.MustCompile(`^(/api/v3)?/orgs/[^/]+/teams/[^/]+/repos/[^/]+/[^/]+$`)
	reOrgItems    = regexp.MustCompile(`^(/api/v3)?/orgs/([^/]+)/actions/(secrets|variables)(/[^/]+)?$`)
	reOrgRepos    = regexp.MustCompile(`^(/api/v3)?/orgs/([^/]+)/actions/(secrets|variables)/([^/]+)/repositories(?:/([^/]+))?$`)
)

const ghPropsRule = "github-properties" // records kept by the glue, one per repo

// ghSettingsBefore answers the calls above; ok=false leaves the call to the rules.
func (s *Server) ghSettingsBefore(r *http.Request, body []byte) (resource.Result, bool) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if m := reOrgRepos.FindStringSubmatch(path); m != nil {
		return s.ghOrgRepos(r, m[1], m[2], m[3], m[4], m[5], body), true
	}
	q, ok := parseGH(r)
	if !ok {
		return resource.Result{}, false
	}
	switch {
	case q.rest == "/properties/values" && (r.Method == http.MethodGet || r.Method == http.MethodPatch):
		return s.ghProperties(r, q, body), true
	case r.Method == http.MethodGet && reOrgSecrets.MatchString(q.rest):
		return s.ghRepoOrgSecrets(q, reOrgSecrets.FindStringSubmatch(q.rest)[1]), true
	}
	return resource.Result{}, false
}

// ghEnvAfter turns the PUT body of an environment into GitHub's
// protection_rules. Each PUT sets them anew: what the body leaves out is off.
func (s *Server) ghEnvAfter(r *http.Request, q ghReq, body []byte, res *resource.Result) {
	if r.Method != http.MethodPut || !reEnv.MatchString(q.rest) || res.Status != 200 && res.Status != 201 {
		return
	}
	var in struct {
		WaitTimer         *int  `json:"wait_timer"`
		PreventSelfReview *bool `json:"prevent_self_review"`
		Reviewers         []struct {
			Type string `json:"type"`
			ID   any    `json:"id"`
		} `json:"reviewers"`
		BranchPolicy map[string]any `json:"deployment_branch_policy"`
	}
	json.Unmarshal(body, &in)
	updated, ok := s.Res.Update(q.path(q.rest), func(env map[string]any) {
		id := idStr(env["id"])
		base, _ := strconv.ParseInt(id, 10, 64) // GitHub's rule ids are integers
		rules := []any{}
		if in.WaitTimer != nil && *in.WaitTimer > 0 {
			rules = append(rules, map[string]any{"id": base*10 + 1, "node_id": "GA_" + id + "1", "type": "wait_timer", "wait_timer": *in.WaitTimer})
		}
		if len(in.Reviewers) > 0 {
			list := []any{}
			for _, rv := range in.Reviewers {
				list = append(list, map[string]any{"type": rv.Type, "reviewer": map[string]any{"id": rv.ID}})
			}
			rules = append(rules, map[string]any{"id": base*10 + 2, "node_id": "GA_" + id + "2", "type": "required_reviewers",
				"prevent_self_review": in.PreventSelfReview != nil && *in.PreventSelfReview, "reviewers": list})
		}
		if in.BranchPolicy != nil {
			rules = append(rules, map[string]any{"id": base*10 + 3, "node_id": "GA_" + id + "3", "type": "branch_policy"})
		}
		env["protection_rules"] = rules
		// null when the body has none. A nil map inside the any would be cloned
		// to {} live while the saved state reads back as null.
		env["deployment_branch_policy"] = nil
		if in.BranchPolicy != nil {
			env["deployment_branch_policy"] = in.BranchPolicy
		}
		delete(env, "reviewers") // request fields, not part of GitHub's answer
		delete(env, "wait_timer")
		delete(env, "prevent_self_review")
	})
	if ok {
		res.Body = updated
	}
}

// ghOrgAfter fits answers to GitHub where the rules' generic ones differ:
//
//	PUT .../orgs/{o}/teams/{t}/repos/{o}/{r}    204 always, no body
//	PUT .../orgs/{o}/actions/secrets/{name}     201 created, 204 updated, no body; encrypted_value is not kept
//	POST|PATCH .../orgs/{o}/actions/variables   201 / 204, no body
//	GET .../orgs/{o}/actions/{secrets|variables} never selected_repository_ids (it is a request field;
//	                                            GET .../{name}/repositories lists the set)
func (s *Server) ghOrgAfter(r *http.Request, res *resource.Result) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if reOrgTeamRepo.MatchString(path) {
		if r.Method == http.MethodPut && res.Status == 200 {
			res.Status, res.Body = http.StatusNoContent, nil
		}
		return
	}
	m := reOrgItems.FindStringSubmatch(path)
	if m == nil {
		return
	}
	kind, item := m[3], m[4] != ""
	switch {
	case r.Method == http.MethodPut && kind == "secrets" && item && (res.Status == 200 || res.Status == 201):
		s.Res.Update(path, func(obj map[string]any) { delete(obj, "encrypted_value"); delete(obj, "key_id") })
		if res.Status == 200 {
			res.Status = http.StatusNoContent
		}
		res.Body = nil
	case r.Method == http.MethodPost && kind == "variables" && !item && res.Status == 201:
		res.Body = nil
	case r.Method == http.MethodPatch && kind == "variables" && item && res.Status == 200:
		res.Status, res.Body = http.StatusNoContent, nil
	case r.Method == http.MethodGet && res.Status == 200:
		body, _ := res.Body.(map[string]any)
		if item {
			delete(body, "selected_repository_ids")
		}
		for _, it := range objList(body[kind]) {
			delete(it, "selected_repository_ids")
		}
	}
}

// ghProperties: GET answers the values as a list; PATCH sets each
// {property_name, value} (a null value removes it) and answers 204.
func (s *Server) ghProperties(r *http.Request, q ghReq, body []byte) resource.Result {
	key := q.path("/properties/values")
	if _, ok := s.Res.Get(q.path("")); !ok && r.Method == http.MethodPatch {
		return ghNotFound("no repo " + q.owner + "/" + q.repo) // GitHub: 404 for a repo that is not there
	}
	if r.Method == http.MethodGet {
		obj, _ := s.Res.Get(key)
		vals, _ := obj["values"].([]any)
		if vals == nil {
			vals = []any{}
		}
		return resource.Result{Status: 200, Rule: "github-glue", Body: vals, Note: fmt.Sprintf("%d properties", len(vals))}
	}
	var in struct {
		Properties []struct {
			Name  string `json:"property_name"`
			Value any    `json:"value"`
		} `json:"properties"`
	}
	if json.Unmarshal(body, &in) != nil || in.Properties == nil {
		return ghInvalid("Repository", "properties", "missing_field")
	}
	for _, p := range in.Properties {
		if p.Name == "" {
			return ghInvalid("Repository", "property_name", "missing_field")
		}
	}
	s.Res.Upsert(ghPropsRule, key, q.path("/properties"), func(obj map[string]any) {
		old, _ := obj["values"].([]any)
		vals := []any{}
		for _, v := range old { // keep the ones this PATCH does not name, in their order
			name := fmt.Sprint(v.(map[string]any)["property_name"])
			named := false
			for _, p := range in.Properties {
				named = named || p.Name == name
			}
			if !named {
				vals = append(vals, v)
			}
		}
		for _, p := range in.Properties {
			if p.Value != nil {
				vals = append(vals, map[string]any{"property_name": p.Name, "value": p.Value})
			}
		}
		obj["values"] = vals
	})
	return resource.Result{Status: http.StatusNoContent, Rule: "github-glue", Note: fmt.Sprintf("set %d properties", len(in.Properties))}
}

// ghRepoOrgSecrets lists the org secrets (or variables) visible to the repo.
func (s *Server) ghRepoOrgSecrets(q ghReq, kind string) resource.Result {
	repo, _ := s.Res.Get(q.path(""))
	repoID := idStr(repo["id"])
	private, _ := repo["private"].(bool)
	list := []any{}
	for _, it := range s.Res.Items("github-org-"+kind+ghSuffix(q.prefix), q.prefix+"/orgs/"+q.owner+"/actions/"+kind) {
		vis, _ := it["visibility"].(string)
		seen := vis == "all" || vis == "" || vis == "private" && private ||
			vis == "selected" && repo != nil && contains(idList(it["selected_repository_ids"]), repoID)
		if !seen {
			continue
		}
		out := map[string]any{"name": it["name"], "created_at": it["created_at"], "updated_at": it["updated_at"]}
		if kind == "variables" {
			out["value"] = it["value"]
		}
		list = append(list, out)
	}
	return resource.Result{Status: 200, Rule: "github-glue", Note: fmt.Sprintf("%d org %s seen", len(list), kind),
		Body: map[string]any{"total_count": len(list), kind: list}}
}

// ghOrgRepos keeps selected_repository_ids of an org secret or variable.
func (s *Server) ghOrgRepos(r *http.Request, prefix, org, kind, name, id string, body []byte) resource.Result {
	path := prefix + "/orgs/" + org + "/actions/" + kind + "/" + name
	sfx := ghSuffix(prefix)
	switch {
	case r.Method == http.MethodGet && id == "":
		obj, ok := s.Res.Get(path)
		if !ok {
			return ghNotFound("no " + path)
		}
		ids := idList(obj["selected_repository_ids"])
		repos := []any{}
		for _, rp := range s.Res.Items("github-repos"+sfx, prefix+"/orgs/"+org+"/repos") {
			if contains(ids, idStr(rp["id"])) {
				repos = append(repos, map[string]any{"id": rp["id"], "name": rp["name"], "full_name": rp["full_name"]})
			}
		}
		return resource.Result{Status: 200, Rule: "github-glue", Note: fmt.Sprintf("%d repos", len(repos)),
			Body: map[string]any{"total_count": len(repos), "repositories": repos}}
	case r.Method == http.MethodPut && id == "":
		var in struct {
			IDs []any `json:"selected_repository_ids"`
		}
		if json.Unmarshal(body, &in) != nil || in.IDs == nil {
			return ghInvalid("Secret", "selected_repository_ids", "missing_field")
		}
		return s.ghSetRepoIDs(path, func([]string) []string { return idList(in.IDs) })
	case r.Method == http.MethodPut:
		return s.ghSetRepoIDs(path, func(ids []string) []string {
			if contains(ids, id) {
				return ids
			}
			return append(ids, id)
		})
	case r.Method == http.MethodDelete && id != "":
		return s.ghSetRepoIDs(path, func(ids []string) []string {
			kept := []string{}
			for _, x := range ids {
				if x != id {
					kept = append(kept, x)
				}
			}
			return kept
		})
	}
	return resource.Result{Status: http.StatusMethodNotAllowed, Rule: "github-glue", Body: map[string]string{"message": "method not allowed"}, Note: r.Method}
}

// ghSetRepoIDs rewrites selected_repository_ids (stored as numbers, as GitHub sends them).
func (s *Server) ghSetRepoIDs(path string, fn func([]string) []string) resource.Result {
	_, ok := s.Res.Update(path, func(obj map[string]any) {
		ids := fn(idList(obj["selected_repository_ids"]))
		nums := []any{}
		for _, x := range ids {
			var n json.Number = json.Number(x)
			if v, err := n.Int64(); err == nil {
				nums = append(nums, v)
			} else {
				nums = append(nums, x)
			}
		}
		obj["selected_repository_ids"] = nums
	})
	if !ok {
		return ghNotFound("no " + path)
	}
	return resource.Result{Status: http.StatusNoContent, Rule: "github-glue", Note: "repositories of " + path}
}

// idList reads a JSON list of ids (numbers or strings) as strings.
func idList(v any) []string {
	list, _ := v.([]any)
	out := []string{}
	for _, x := range list {
		out = append(out, idStr(x))
	}
	return out
}

// idStr prints an id from decoded JSON: 123456789, not 1.23456789e+08.
func idStr(v any) string {
	if f, ok := v.(float64); ok && f == math.Trunc(f) {
		if f == 0 {
			return "0" // not "-0"
		}
		return strconv.FormatFloat(f, 'f', -1, 64) // int64(1e20) would overflow
	}
	return fmt.Sprint(v)
}

// objList reads a decoded JSON array of objects.
func objList(v any) []map[string]any {
	out := []map[string]any{}
	items, _ := v.([]any)
	for _, x := range items {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
