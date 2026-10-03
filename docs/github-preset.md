# GitHub preset: research notes (2026-12-03)

Question (MOCKAPOT-9): can the official OpenAPI description and/or the LLM mode give GitHub answers that Backstage's GitHub actions accept, so stubs stop being hand-written?

## Source

- Repo `github/rest-api-description`, commit `6d14f829a5` (2026-12-03T04:37Z).
- `descriptions/api.github.com/api.github.com.json`: 14.5 MB, OpenAPI 3.0.3, 845 paths, 1288 operations, server `https://api.github.com`.
- `descriptions/ghes-3.23/ghes-3.23.json`: 12.0 MB, server `{protocol}://{hostname}/api/v3`.
- Download: 2.3 s (api.github.com), 4.1 s (ghes-3.23) on the home line.
- Examples: 933 of 1288 operations have a 2xx example, via `examples` → `$ref` to `components.examples` (542). mockapot already reads `examples`.

## Spec only (`specs/ghes-3.23.json`, LLM off)

- mockapot loads it in under 1 s. Measured 2026-12-03: parsing allocates 1.1 GB of short-lived garbage, 73 MB stays live; after the load mockapot returns the garbage to the OS, physical footprint 682 → 161 MB (macOS RSS still shows ~630 MB until the kernel reclaims the freed pages; Linux RSS drops at once). The ~650 MB peak during the load itself comes from kin-openapi and stays.
- Bug found and fixed: the GHES server URL has variables, `url.Parse` failed on `{protocol}`, so the `/api/v3` base path was lost and nothing matched. Variables are now filled with their defaults first.
- Every call answered in under 1 ms with the documented shape, including `permissions` on `GET /repos/{owner}/{repo}` (the field whose absence broke Backstage).
- But the data is the example's: `octocat/Hello-World`, `https://api.github.com/...` URLs, a fixed blob sha for every blob, PR #1347. Usable for "does the client parse it", not for a flow that reads back what it created.

## LLM mode (no spec, hint "GitHub Enterprise Server REST API v3")

| call | status | first call | shape |
|---|---|---|---|
| GET repos/{o}/{r} | 200 | 10.0 s | right names, `permissions` present (pull only) |
| POST orgs/{o}/repos | 201 | 11.9 s | right names, admin permissions, URLs on the mock host |
| POST git/blobs | 201 | 3.3 s | sha only |
| POST pulls | 201 | 7.8 s | number 1, head ref, mock URL |

Right names and plausible shapes, but 3–12 s per new request (cached afterwards), and not consistent: one answer used `github.com` URLs, the next the mock host. With the spec loaded, spec examples win over the LLM, so these paths never reach it. Verdict: useful for endpoints nobody wrote rules for, not as the base.

## What the preset does instead

`-preset github` writes into the mocks dir (never overwriting):

- `resources.json`: stateful repos (`POST /api/v3/orgs/{owner}/repos` → `/api/v3/repos/{owner}/{name}`, 404 before, 422 on repeat, `permissions` admin, private) and pulls (numbered per repo from 1; `head`/`base` strings from the body become `{ref, sha, label}` objects, as GitHub answers). The same two rules again without `/api/v3` for api.github.com clients.
- Lifecycle (2026-12-05), in `resources.json` for both prefixes, on the generic rule fields `filters`, `listWrap`, `listIn`, `actions` and others (see the agent guide `/llm.md`):
  - pulls: `GET …/pulls?state=open|closed|all` (default open), `head`, `base`, `per_page`/`page`; `PUT …/pulls/{n}/merge` (405 when not open) sets `state: closed`, `merged`, `merged_at`, `merge_commit_sha`; `GET …/merge` is 204 or 404; `PATCH state=closed` sets `closed_at`, reopening clears it.
  - reviews: `POST|GET …/pulls/{n}/reviews`, `event` APPROVE/REQUEST_CHANGES/COMMENT stored as APPROVED/CHANGES_REQUESTED/COMMENTED; 404 for a PR that does not exist.
  - Actions: `POST …/actions/workflows/{file}/dispatches` (204) creates a queued run named after the file (`bootstrap.yml` → `Bootstrap`); `GET …/actions/runs` and `…/workflows/{file}/runs` answer `{total_count, workflow_runs}`, newest first, with `status`/`branch`/`event` filters; `GET …/runs/{id}`, `…/jobs`, `…/pending_deployments`; `POST …/pending_deployments` approved → `in_progress`, rejected → `completed`/`failure` (422 unless the run is `waiting`); `cancel`, `rerun`. The mock never advances a run on its own: the simulation does it with `PATCH …/actions/runs/{id}`, so tests stay deterministic.
  - deployments: `POST|GET …/deployments` (`?environment=`, `ref`, `sha`, `task`), `POST|GET …/deployments/{id}/statuses` (newest first, 404 for a missing deployment).
  - check runs: `POST …/check-runs`, `PATCH …/check-runs/{id}` (`status: completed` sets `completed_at`), `GET …/commits/{sha}/check-runs` as `{total_count, check_runs}`. Only a sha works as `{ref}`, not a branch name.
  - Checked with the real `octokit` client: reviews, merge, checkIfMerged, list by state, dispatch, listWorkflowRuns(ForRepo), reviewPendingDeploymentsForRun, listJobs, deployments and statuses, checks.listForRef.
  - Issues, comments, labels, rulesets, generate (2026-12-05): issues share numbers with pulls (`seqIn`), comments have store-wide ids (`{{gid}}`) and need an existing PR or issue, labels live on the PR or issue record (`POST`/`PUT`/`DELETE …/issues/{n}/labels`), rulesets are records (`POST …/rulesets`, or put them in `resources.json` as fixtures by creating them at start) and `GET …/rules/branches/{b}` returns the rules of active rulesets whose `ref_name` conditions match (`~ALL`, `~DEFAULT_BRANCH`, `refs/heads/<glob>` with `**`).
  - With `-git-store` and a pushed repo (`internal/server/githubglue.go`, `internal/gitrepo/github.go`): PR create is 422 Validation Failed for a missing `head`/`base` branch and stores the real tips; `PATCH /repos/{o}/{r}` with a missing or null `default_branch` is 422 (an existing one also moves HEAD, so `~DEFAULT_BRANCH` rulesets and dispatches follow it); a dispatched run gets the ref's real tip as `head_sha`; file names keep non-ASCII characters; `GET …/branches`, `…/branches/{b}`, `…/compare/{a}...{b}` (status, ahead_by, behind_by, commits, files) and `…/pulls/{n}/files` read git; `POST /repos/{t}/{tr}/generate` copies the template's bare repo (default branch only unless `include_all_branches`); a dispatch of a workflow file missing on the ref is 404. A repo nobody pushed gets no git checks.
  - Checked with the real `octokit`: createUsingTemplate, listBranches, getBranch, compareCommits, pulls.create (422 and real sha), pulls.listFiles, issues.createComment/listComments (404 on a missing PR), addLabels/listLabelsOnIssue, getBranchRules, repos.update default_branch 422, createWorkflowDispatch 204/404.
  - Merge changes the record only: the base branch in git does not move and `merge_commit_sha` is a made-up sha. Push the merge yourself if a later step reads the merged tree.
  - A mocks dir made by an older preset keeps its `resources.json` (presets never overwrite): delete it and start with `-preset github` again to get these rules.
- Templates use `regexExtract` on the path, so every stub serves both prefixes and branch names with `/` (`refs/heads/feature/x`).
- `mappings/gh-*.json`: templated stubs for users/orgs, git blobs/trees/commits (sha = sha1 of the body), refs create/update, commits list, branch protection, a GraphQL fallback.
- Only with `-preset-spec` (off by default since 2026-12-03): `specs/ghes-3.23.json` (pinned commit), so everything else answers with the documented shape. Off by default because in the Backstage sequence it answered one call (`contents/catalog-info.yaml`, with the example's README) for a 12 MB download and ~160 MB of RAM once loaded (the load itself peaks near 650 MB for about a second).
- git push works through the built-in git handler.

Measured: the Backstage "new service" sequence (user, repo 404, create, 422, get, git push via isomorphic-git, branch protection, commits, blobs, refs, PR, GraphQL, contents) runs end to end against a fresh `-preset github` dir, every call answered.

## Known gaps

- `head`/`base` of a created PR are the request strings, not GitHub's `{ref, sha, repo}` objects.
- `contents/...` comes from the spec example (octokit README), not from what was pushed.
- GraphQL has only a fallback; add `graphqlOperation` stubs for real queries.

## Re-evaluate when

- The spec commit is bumped (check `CHANGELOG.md` in the repo for removed paths).
- Haiku latency drops under ~1 s: then LLM could fill uncovered endpoints by default.
