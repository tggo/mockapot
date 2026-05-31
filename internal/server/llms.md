# mockapot — guide for agents

mockapot is a local mock HTTP server. A service under development points its external API base URLs here instead of the real APIs (Google, Backstage, Stripe, internal services…), so it runs in isolation. You control it through the admin API below; everything a human sees in the dashboard you can read and change with HTTP.

## This instance (live)

- Base URL: `[[.Base]]`
- Mode: [[.Mode]]
- LLM fallback: [[.LLM]]
- Specs loaded: [[.Specs]]
- Stubs loaded: [[.Stubs]]
- Requests served since start: [[.Counts]]
- Dashboard for humans: `[[.Base]]/__ui/`

## How a request is answered

The first source that can answer wins:

1. **stub**: a WireMock-format mapping file (`<dir>/mappings/*.json`)
2. **state**: a resource rule from `<dir>/resources.json` covers the path: POST to the collection creates an item, GET/PATCH/PUT/DELETE on the item work on it (404 before it exists, conflict on a second create), GET on the collection lists. See "Stateful resources".
3. **git**: git smart-HTTP (`/<owner>/<repo>.git/info/refs?service=…`, `…/git-receive-pack`, `…/git-upload-pack`). `git push` always works: by default the pack is accepted and discarded (sink: empty repo, correct report-status with side-band). With `-git-store` pushes land in bare repos under `<dir>/git/<owner>/<repo>.git` (created on first push) and can be cloned back or read with `git log`. The `.git` suffix is optional (`/acme/svc` and `/acme/svc.git` are one repo). `GET /__admin/git` lists the kept repos; `DELETE /__admin/git` (or `DELETE /__admin/resources?git=true`, together with the state) deletes them so a rerun can push the same names. With `-git-store` GitHub's REST calls on the same repos also work on the bare repo, before any stub: `POST …/git/blobs|trees|commits|refs`, `PATCH …/git/refs/heads/<b>` (422 if not fast-forward without `force`), `GET …/git/ref/<r>`, `GET …/git/commits/<sha>`, `GET …/commits?sha=<ref>`, `GET …/git/trees/<ref>[?recursive=1]` (branch, tag or sha; 404 for an unknown ref), `GET …/contents/<path>?ref=` (file in base64, or the bytes with `Accept: application/vnd.github.raw`; directory listing; 404). A repo never pushed is not answered by git: the call goes on to stubs and the preset's rules. `…` is `/repos/<owner>/<repo>` with or without `/api/v3`. So octokit's createPullRequest (Backstage `publish:github:pull-request`) leaves a real branch you can check with `git branch -a`.
4. **rec**: record mode only. The request is proxied to the real API and the answer is saved as a stub.
5. **spec**: an OpenAPI 3 / Swagger 2 operation (`<dir>/specs/`) that has an explicit `example`
6. **llm**: if on, Claude Haiku invents a realistic answer (following the spec schema and status when the path is in a spec) and it is **saved as a stub** (`llm-*.json`). The same request is then instant and identical.
7. **spec**: data generated from the schema (LLM off)
8. **miss**: 404 `{"mockapot": "...", "request": "...", "nearest": [...]}`. `nearest` (also in the journal entry as `hints`) lists up to 3 stubs that almost matched, closest first: `{"stub","method","path","distance","why":["path: want /api/v3/graphql, got /api/graphql", "header Authorization: missing", ...]}`. Read `why` before writing a new stub: often the fix is one character in an existing one.

Every request goes to a journal: method, URI, request and response headers and bodies (≤64 KB), source, stub file, status, timings, LLM time, errors. Credential headers (`Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`, ...) are stored as `Bearer [redacted]` / `[redacted]` unless mockapot runs with `-log-secrets`; stubs still match on the real values.

The admin API refuses browser requests from other sites (403 on a cross-site `Origin` or `Sec-Fetch-Site`); curl and agents are not affected. Mocked responses carry `Content-Security-Policy: sandbox`, so HTML a stub serves cannot call the admin API.

## Proxy mode (`-proxy`)

The service under test keeps its real URLs: start it with `HTTPS_PROXY=http://<this instance>` and make it trust `GET /__admin/ca.pem` (Node: `NODE_EXTRA_CA_CERTS`, Python: `REQUESTS_CA_BUNDLE`/`SSL_CERT_FILE`, Linux Go: `SSL_CERT_FILE`, curl: `--cacert`). Add `"host": "api.stripe.com"` to a stub's `request` to answer only that host; without it a stub answers every host. Journal entries carry `host`, and `proxied` ("https"/"http") when the request came through the proxy. `-record proxy` records unknown requests from their real host. Through the proxy `/__admin/` is never ours.

## Admin API

All JSON. `B=[[.Base]]`

| Call | What it does |
|---|---|
| `GET $B/__admin/status` | mode, uptime, stub count, specs, `llm{configured,on,hint,model}`, `counts` per source |
| `GET "$B/__admin/requests?source=&limit=100"` | journal, newest first. source: `stub` `proxy` `webhook` `state` `spec` `llm` `rec` `git` `miss` `error` |
| `GET $B/__admin/requests/{id}` | one entry with all headers and bodies |
| `POST $B/__admin/requests/count` | body = a request pattern (the `request` part of a stub, same matchers) → `{"count","scanned"}` |
| `POST $B/__admin/requests/find` | same pattern → `{"requests":[...]}` oldest first |
| `GET $B/__admin/requests.har` | the in-memory journal as HAR 1.2 (opens in Chrome DevTools, mitmproxy, Charles) |
| `POST $B/__admin/import/har[?host=true]` | body = a HAR file → one stub per call (like record mode: status, body and response headers such as Location, Link, ETag and CORS; hop-by-hop, encoding, length, Date and Set-Cookie dropped) → `{"imported","files","skipped":[{"url","why"}]}`; `host=true` pins each stub to its host |
| `GET $B/__admin/requests/unmatched` | `{"requests":[...]}` that no source answered (`miss`) |
| `DELETE $B/__admin/requests` | clear the in-memory journal and counters |
| `GET $B/__admin/events` | live stream of entries (SSE: `curl -N`) |
| `GET $B/__admin/mappings` | `[{"file","mapping"}]` in match order |
| `POST $B/__admin/mappings` | add a stub; body = one WireMock mapping; returns `{"file"}` |
| `DELETE $B/__admin/mappings/{file}` | delete a stub file |
| `POST $B/__admin/reload` | re-read mappings from disk after editing files |
| `GET $B/__admin/resources` | resource rules and every item created so far |
| `POST $B/__admin/resources[?mode=]` | add a resource rule, saved to `resources.json`. A taken `name` is 409; `?mode=append` adds another route to the same items (rules share items by name, e.g. a template `generate` endpoint next to `POST /orgs/{o}/repos`), `?mode=replace` drops the old rule |
| `DELETE $B/__admin/resources` | forget all created items (rules stay) |
| `GET $B/__admin/ca.pem` | proxy mode: the CA certificate clients must trust (404 without `-proxy`) |
| `PUT $B/__admin/config` | `{"llm": true/false, "hint": "Google Calendar API v3"}`; 409 if no LLM key |

Admin calls, `/__ui/` and this guide are not journaled.

### Verifying what the service sent

```sh
curl -s -X POST $B/__admin/requests/count -d '{"method":"POST","urlPath":"/v1/charges",
  "bodyPatterns":[{"matchesJsonPath":{"expression":"$.amount","equalTo":"100"}}]}'
# {"count":2,"scanned":5}
```

Only the in-memory journal is searched: the last [[.JournalSize]] requests (`scanned` says how many). Bodies over 64 KB were cut when logged, and credential headers are `[redacted]` unless the instance runs with `-log-secrets`, so match those by presence (`contains`/`matches` on the scheme), not by value. Clear the journal (`DELETE $B/__admin/requests`) before the step you want to check. Unknown keys in the pattern are a 400, never "match everything".

## Stub format (WireMock subset)

```json
{
  "priority": 5,
  "request": {
    "method": "GET",
    "urlPath": "/v1/users/42",
    "headers": {"Authorization": {"matches": "Bearer .*"}},
    "queryParameters": {"expand": {"equalTo": "team"}}
  },
  "response": {
    "status": 200,
    "headers": {"X-Request-Id": "abc"},
    "jsonBody": {"id": 42, "name": "Ada"}
  }
}
```

- request: `method` (or `ANY`), and one of `url` (path+query, exact), `urlPath` (exact), `urlPattern` / `urlPathPattern` (regex, anchored). `headers` / `queryParameters` take exactly one of `equalTo`, `contains`, `matches`, `doesNotMatch`, `absent`. As in WireMock, a header or query parameter that is not sent fails every matcher except `{"absent": true}`; `{"absent": false}` means "sent, any value". An unknown key, zero or two matchers, or a bad regex is a 400 (startup error in a file).
- response: `status`, `headers`, and one of `jsonBody`, `body` (string), `base64Body` (binary bytes, standard base64), `bodyFileName` (file in `<dir>/__files/`, sent byte for byte).
- Journal entries carry `reqSize`/`respSize` (full bytes). A body that is not text (invalid UTF-8 or control bytes, e.g. a git pack) is stored base64 with `reqBodyEnc`/`respBodyEnc: "base64"`; decode with `jq -r .reqBody | base64 -d`.
- `bodyPatterns` (request, all must match): `{"equalTo"|"contains"|"matches": "..."}` on the raw body; `{"equalToJson": {...}}` (key order and spacing ignored; add `"ignoreExtraElements": true` for a subset, `"ignoreArrayOrder": true`); `{"matchesJsonPath": "$.a.b"}` (path selects something) or `{"matchesJsonPath": {"expression": "$.a", "equalTo": "x"}}`; `{"graphqlOperation": "GetRepo"}` (operationName, or the name in `query GetRepo {`); `{"doesNotMatch": "regex"}` on the raw body; `{"equalToXml": "<a id=\"1\"><b>2</b></a>"}` (same elements and namespaces, attributes in any order, trimmed text; namespace prefixes, comments and whitespace between tags ignored; child order matters); `{"matchesXPath": "//item[@sku='A-1']"}` or `{"matchesXPath": {"expression": "//qty/text()", "equalTo|contains|matches|doesNotMatch": "2"}}` (full XPath 1.0, incl. `count(//x)`). JSONPath subset: `$.a.b`, `$['a b']`, `[0]`, `[-1]`, `[*]`, `$..key`; no filters.
- Stubs saved by `rec` and `llm` are pinned to the request body (`equalToJson` for JSON, `equalTo` for text), so different POSTs to one URL get different saved answers.
- Response templating, only with `"transformers": ["response-template"]` in the response: `{{request.method}}`, `{{request.url}}`, `{{request.path}}`, `{{request.path.N}}` (0-based segment; `.[N]` and `request.pathSegments.[N]` also work), `{{request.query.x}}`, `{{request.headers.X-Y}}`, `{{request.host}}`, `{{request.body}}`, `{{jsonPath request.body '$.name'}}`, `{{sha1 request.body}}`, `{{sha1 (jsonPath request.body '$.content')}}`, `{{regexExtract request.path '/git/refs/(.+)$'}}` (group 1, else the whole match), `{{uuid}}`, `{{now}}`. Works in `body`, `jsonBody` strings (values are JSON-escaped) and headers. An unknown expression is left as is.
- `priority`: lower wins (default 5). Not supported: WireMock scenarios (use stateful resources instead).
- Slow and broken APIs, for timeouts and retries: `"fixedDelayMilliseconds": 1500`, `"delayDistribution": {"type": "uniform", "lower": 200, "upper": 900}` or `{"type": "lognormal", "median": 80, "sigma": 0.6, "maxValue": 5000}` (added on top; lognormal gives a real API's long tail: sigma 0.5 puts p99 at ~3.2× the median, sigma 1 at ~10×), `"fault": "CONNECTION_RESET_BY_PEER" | "EMPTY_RESPONSE" | "MALFORMED_RESPONSE_CHUNK" | "RANDOM_DATA_THEN_CLOSE"`. Every delay is scaled by the latency mode: `-latency off` (dev, unit tests: no delays), `real` (default) or `x3` (a degraded vendor); change it at run time with `POST $B/__admin/latency {"latency":"off"}`. The journal entry's `delayMs` is the injected part of `durationMs`. In `-serve` mode (a deployed mock) admin changes need `Authorization: Bearer <token>`, and there is no LLM or record mode; `GET $B/__metrics` gives Prometheus counters per stub. Chaos, for load tests of retries and circuit breakers: `"chaos": [{"rate": 0.02, "status": 429, "headers": {"Retry-After": "2"}, "jsonBody": {...}}, {"rate": 0.005, "fault": "CONNECTION_RESET_BY_PEER"}, {"rate": 0.001, "hang": true}]` in `response` answers that share of requests with the failure instead (rates add up to at most 1; each rule has exactly one of status, fault, hang; hang lasts until the client gives up). Chaos is **off** unless mockapot runs with `-chaos on` (or `x3`: every rate times 3); `-chaos-seed 42` or `POST $B/__admin/chaos {"chaos":"on","seed":42}` makes the sequence reproducible. Journal entries answered by chaos have `chaos: true` and `detail: "chaos: 429"`. A delay ends early when the client gives up; a fault shows in the journal with status 0 and `detail: simulated fault: ...`.
- Request bodies over 64 MB (`-max-body`) get 413; an upload that breaks off gets 400, never an answer built from half a body.

### Partial mocking: `proxyBaseUrl`

Mock a few endpoints and let the rest reach the real API: a low-priority catch-all stub forwards, specific stubs above it answer.

```json
{"priority": 10, "request": {"urlPathPattern": "/api/.*"},
 "response": {"proxyBaseUrl": "https://api.example.com",
   "additionalProxyRequestHeaders": {"Authorization": "Bearer <real token>"},
   "removeProxyRequestHeaders": ["Cookie"]}}
```

The request goes to base URL + its own path and query; the answer is returned as is and **not** saved (use `-record` to save). Journal source `proxy`, `detail` = the URL called.

### Stateful answers in words: prompt stubs

Instead of WireMock scenarios, describe the behaviour and let the LLM answer from the history. Needs `-llm` (503 otherwise).

```json
{"group": "order-7", "request": {"method": "GET", "urlPath": "/orders/7"},
 "response": {"prompt": "Return {\"id\":7,\"status\":...,\"approvedAt\":...}. status is pending until POST /orders/7/approve succeeded, then done; approvedAt is that time.", "cache": true}}
{"group": "order-7", "request": {"method": "POST", "urlPath": "/orders/7/approve"}, "response": {"status": 204}}
```

Each request to a prompt stub sends the model the prompt, the last 20 requests answered by any stub of the same `group` (method, path, body and answer clipped to 2 KB, with times) and the current request. Answers are never saved; journal source `llm`, detail `prompt stub, N earlier request(s) in group …`. Requests of one group run one at a time. `"cache": true` reuses the answer for the same history and request (times ignored), so a repeated test run is deterministic and free; `DELETE $B/__admin/requests` resets the history.

### Webhooks after a response

A stub can call the service back once its answer is sent (a Stripe event, a CI callback):

```json
{"request": {"method": "POST", "urlPath": "/v1/checkout/sessions"},
 "response": {"status": 200, "jsonBody": {"id": "cs_1"}},
 "serveEventListeners": [{"name": "webhook", "parameters": {
   "method": "POST", "url": "http://localhost:3000/webhooks/stripe",
   "headers": {"Stripe-Signature": "t=1,v1={{sha1 request.body}}"},
   "jsonBody": {"type": "checkout.session.completed", "data": {"customer": "{{jsonPath request.body '$.customer'}}"}},
   "delay": {"type": "fixed", "milliseconds": 500}}}]}
```

`url`, `headers` and `body`/`jsonBody` are always templated from the triggering request. `delay`: `{"type":"fixed","milliseconds":N}` or `{"type":"uniform","lower":N,"upper":M}`. Each call is its own journal entry, source `webhook`, after the request that caused it, with the target's status and body; a failed call has status 0 and the error in `detail`. No retries. The service must be reachable from mockapot (in Docker: `host.docker.internal`).

## Presets

`mockapot -preset github` adds ready-made GitHub mocks (both GHES `/api/v3/...` and api.github.com paths without the prefix) into the dir: stateful repos and pulls in `resources.json` (PR merge `PUT …/pulls/{n}/merge`, reviews, `?state=` filter and paging; Actions runs from `POST …/actions/workflows/{file}/dispatches` with `{total_count, workflow_runs}` lists, `pending_deployments` approve/reject, jobs, cancel, rerun; deployments and statuses with `?environment=`; check runs and `GET …/commits/{sha}/check-runs`). Issues share numbers with pulls; issue comments (`…/issues/{n}/comments`, 404 for a missing PR or issue) have store-wide ids; labels on `…/issues/{n}/labels`; rulesets via `POST …/rulesets` and `GET …/rules/branches/{b}`; `POST /repos/{template}/generate`. With `-git-store` and a pushed repo, git backs the records: PR create checks `head`/`base` branches (422) and stores their real tips as `head.sha`/`base.sha`, `PATCH` of `default_branch` must name a branch, `GET …/branches[/{b}]`, `GET …/git/trees/{ref}`, `…/compare/{base}...{head}` and `…/pulls/{n}/files` come from git, generate copies the template's repo (default branch, or all with `include_all_branches`), and a dispatch is 404 when `.github/workflows/{file}` is not on the ref. Before the first push (or without `-git-store`) only the records answer. A simulation moves a run or check run along with `PATCH` on its item (`{"status": "completed", "conclusion": "success"}`), templated stubs `gh-*.json` (users, git blobs/trees/commits/refs, commits, branch protection, GraphQL fallback). Existing files are never overwritten, so edit them freely. PR create needs `head` and `base` (422 otherwise) and answers them as `{ref, sha, label}`; refs with `/` in the branch name work. Point the client at `http://<mock>/api/v3` or `http://<mock>` (REST), `/api/graphql` or `/graphql` and `/<owner>/<repo>.git` (git). Backstage's GitHub catalog query (`repositories(...)` with `catalogInfoFile: object(expression: ...)`, POST `/graphql` or `/api/graphql`) is answered from the repo records plus the git store (the file at `HEAD:catalog-info.yaml` or `branch:path`, else null; paged by `first`/`after`); other GraphQL queries stay with the `gh-graphql.json` fallback. Endpoints none of these cover are a miss (with hints): add a stub.

Vendor presets (`amplitude`, `appsflyer`, `esputnik`, `google-analytics-admin`, `intercom`, `onesignal`; `-preset intercom,onesignal`) are plain stubs written from the vendors' public docs. Each is pinned to the vendor's real host (proxy mode) and has a twin under `/<preset>/...` (point the base URL at `http://<mock>/intercom`). When only host:port of the base URL can change, `-preset intercom:8081` serves the preset on its own port with the vendor's own paths (`http://<mock>:8081/contacts`); admin stays on the main port. Latency is a log-normal estimate, and `-chaos on` adds the documented 429 answers. Endpoint tables, estimates and unverified parts: `docs/vendor-presets.md`. Only Intercom has a spec (`-preset-spec`, MIT, pinned). `-preset-spec` also downloads the GHES OpenAPI spec so every endpoint answers with the documented shape, at the cost of a 12 MB download and ~160 MB of RAM.

## Stateful resources

For APIs where a create must be visible to a later read (create repo, then get repo). A body field that is a plain value never replaces a default that is an object: take it into a variable with `fromBody` and shape it in `defaults` (`"head": {"ref": "{{head}}", "sha": "{{sha}}"}`). Placeholders in defaults: `{{var}}`, `{{seq}}`, `{{uuid}}`, `{{sha}}` (40 hex), `{{now}}`, `{{host}}`. `{{host}}` is the Host header of the request, so links follow the address the client used (`localhost:8080` and `127.0.0.1:8080` give different `clone_url`s); start with `-public-host mock.local:8080` to make it fixed. `<dir>/resources.json`:

```json
{"persist": false,
 "resources": [{
   "name": "github-repos",
   "collection": "/api/v3/orgs/{owner}/repos",
   "item": "/api/v3/repos/{owner}/{name}",
   "fromBody": {"name": "$.name"},
   "conflictStatus": 422,
   "defaults": {"id": "{{seq}}", "full_name": "{{owner}}/{{name}}", "permissions": {"admin": true}}
 }]}
```

- Variables come from the collection path (`{owner}`) and from the create body (`fromBody`, JSONPath). Every `{var}` of `item` must come from one of them.
- The stored item is `defaults` overlaid with the request body. In `defaults`, `{{var}}`, `{{seq}}` (a number when it is the whole value; counts creates), `{{uuid}}` and `{{now}}` are filled in.
- `"afterSeparator": {"head": ":"}` keeps the part of a `fromBody` value after the separator when it has one (GitHub sends a PR head as `owner:branch`).
- Create answers 201 with the item; a second create of the same item answers `conflictStatus` (default 409) with `conflictBody` (default `{"message": "already exists: <item>"}`); a body without a `fromBody` field answers 422. PUT on a missing item creates it.
- `persist: true` keeps items in `<dir>/resources.state.json` across restarts. Reset with `DELETE $B/__admin/resources`. Stubs still win over rules.

Lifecycle (all optional; the GitHub preset uses them for PRs, Actions runs, deployments and check runs, so read its `resources.json` as the worked example):

| Field | Does |
|---|---|
| `filters: {"state": "state"}` | `?state=open` keeps items whose `state` is `open`; `all` keeps all; dotted fields work (`"base": "base.ref"`). A PATCH with `null` for a filtered field leaves it as it was |
| `filterDefaults: {"state": "open"}` | value used when the query has none |
| `paginate: true` | `?per_page=` (default 30, also for a bad value; max 100) and `?page=` |
| `newestFirst: true` | last created first |
| `listWrap: {"items": "workflow_runs", "count": "total_count"}` | list answered as an object; `count` is the total before paging |
| `listIn: "/repos/{owner}/{repo}/actions/runs"` | the list an item is created into and a GET lists from, when that is not the request path (a dispatch creates a run; `/commits/{ref}/check-runs` lists check runs) |
| `listWhere: {"head_sha": "{{ref}}"}` | keep items whose field equals the filled template |
| `createStatus: 204` | status of a create (204 = no body); with `upsert`, of the PUT that creates |
| `upsert: true` | items are made by `PUT` on the item path, so item vars may come from that path alone (`PUT /repos/{owner}/{repo}/environments/{env}`, body optional); POST to the collection is 405. The collection may be another path whose vars are all item vars: `item` `/orgs/{org}/teams/{slug}/repos/{owner}/{repo}` with `collection` `/repos/{owner}/{repo}/teams` |
| `valueMap: {"event": {"APPROVE": "APPROVED"}}` | store a `fromBody` value as another |
| `requireParent: "/repos/{owner}/{repo}/pulls/{number}"` | create is 404 unless that item exists (any rule); a list means any of them |
| `seqIn: "/repos/{owner}/{repo}/numbers"` | the counter `{seq}` comes from, so two rules share numbering (issues and pulls) |
| `onPatch: [{"when": {"state": "closed"}, "set": {"closed_at": "{{now}}"}}]` | extra fields a PATCH with those values sets |
| `actions: [{"method": "PUT", "path": "/merge", ...}]` | endpoint under the item: `require` (else `requireStatus`, default 409, with `requireMessage`), `whenBody` (picks among actions on one path), `set`, `status` (default 200; 204 = no body), answer `respond` (template) or `respondField` (+ `wrap`) or the item |

`{{gid}}` (also usable as `{gid}` in `item`) is an id unique in the whole store, like GitHub's ids; `{{seq}}` stays a per-list number. Templates in `defaults`, `set` and `respond` also take `{{item.a.b}}` (in `respond`: the item after `set`; inside `set`: the item before it; keeps its JSON type when it is the whole value) and modifiers `{{workflow_id|stem|title}}` (`deploy-prod.yml` → `Deploy prod`; also `upper`, `lower`). Several rules with one name share items: add one with `POST $B/__admin/resources?mode=append`.

## Sessions (`-session <id>`)

Every run is a session (except `-serve`): without `-session` a new `auto-<date>-<time>` one (newest 20 kept; the start log prints `-session <id>` to restore it), with `-session <id>` an existing one is restored. `<dir>/sessions/<id>/` holds the records (`state/resources.state.json`, rewritten after every change), the git-store repos (`git/`; `-session` turns `-git-store` on) and `events.jsonl` (one line per change, in order, with time). A restart with the same `-session` restores the saved state (not a replay: ids, shas and times stay as clients saw them). Seeds are saved starting points: `POST $B/__admin/sessions/{id}/snapshot {"seed":"name"}`, then `POST $B/__admin/sessions {"seed":"name","session_id":"run-1"}` makes a clean copy and switches to it (or start with `-session run-1 -seed name`). Also `GET $B/__admin/sessions`, `POST $B/__admin/sessions/{id}/switch`, `POST $B/__admin/sessions/reset` (active session back to its seed), `DELETE $B/__admin/sessions/{id}`, `DELETE $B/__admin/seeds/{name}`. Rules and stubs are shared by all sessions. Details: docs/sessions.md.

## Recipes

**Different answers on one URL (GraphQL).** One stub per operation:
```sh
curl -s -X POST $B/__admin/mappings -d '{"request":{"method":"POST","urlPath":"/api/graphql","bodyPatterns":[{"graphqlOperation":"GetRef"}]},"response":{"jsonBody":{"data":{"repository":{"ref":null}}}}}'
```

**Echo the request into the answer.** A create endpoint that returns what was asked, with a fresh sha per body (write the mapping to a file to avoid shell quoting):
```json
{"request": {"method": "POST", "urlPathPattern": "/orgs/[^/]+/repos"},
 "response": {"status": 201, "transformers": ["response-template"],
   "jsonBody": {"full_name": "{{request.path.1}}/{{jsonPath request.body '$.name'}}", "node_id": "{{sha1 request.body}}"}}}
```

**Find what the service is missing.** Run the service against the mock, then:

```sh
curl -s "$B/__admin/requests?source=miss" | jq -r '.[] | "\(.method) \(.uri)"' | sort | uniq -c
```

Each line is an endpoint that needs a stub, a spec, or the LLM.

**Add a stub.**

```sh
curl -s -X POST $B/__admin/mappings -d '{"request":{"method":"GET","urlPath":"/v1/users/42"},"response":{"status":200,"jsonBody":{"id":42,"name":"Ada"}}}'
```

**Make one stub cover many URLs.** Use `urlPathPattern`, e.g. `"/v1/users/[0-9]+"`, then delete the narrower stubs.

**Let the LLM fill gaps, then freeze.** `PUT /__admin/config {"llm":true,"hint":"<what API this is>"}`, exercise the service, review the new `llm-*` stubs (`GET /__admin/mappings`), fix or delete bad ones, then turn the LLM off. The run is then offline and deterministic.

**See exactly what the service sent.** `GET /__admin/requests/{id}` gives you the request headers and body. Use it to check auth headers, payload shape and query params.

**Watch live.** `curl -N $B/__admin/events`: one `data: {...}` line per request.

## Rules for agents

- Read `GET /__admin/status` first. Don't assume the LLM is on or that specs are loaded.
- Prefer a stub over the LLM when you know the answer: stubs are free, instant and reviewable.
- Each LLM call costs money and takes 2–12 s. LLM stubs match the **exact URL including query**, so any other query value means a new call. Widen them to `urlPath` / `urlPathPattern` when the query doesn't matter.
- A stub matches the body only when it has `bodyPatterns`; without them one stub answers every body for its method+URL. Stubs saved by `rec` and `llm` pin the body automatically. A bodyPatterns entry with an unknown key, or with zero or two matchers, is rejected (400 on POST, startup error for a file).
- Don't delete stub files you didn't create without saying so. Hand-written ones carry intent.
- The journal stores headers as sent, including `Authorization`. Don't copy tokens out of it.
- gRPC is not supported (e.g. `cloud.google.com/go` Pub/Sub, Firestore). Use the official emulators for those.
