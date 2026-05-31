---
name: mockapot
description: Run and control mockapot — a local mock HTTP server (github.com/tggo/mockapot) that stands in for external APIs (Google REST APIs, Backstage, Stripe, any OpenAPI/Swagger spec, or an API with no spec at all) so a service can run in isolation. Use when a service fails locally because it can't reach an external API, when the user says "замокай API", "підніми мок", "mockapot", "mock the Google API", "запусти сервіс ізольовано", "зроби стаб", "що сервіс викликав", "подивись трафік мока", or when an agent needs to add/inspect/delete stubs, read the request journal, record a real API, or toggle the LLM fallback. Drives everything through the admin HTTP API with curl.
---

# mockapot

One Go binary. Each request is answered by the first source that can:

1. **stub** — WireMock-format file in `<dir>/mappings/*.json`
1. **preset** — start with `-preset github` for a GitHub Enterprise mock (repos, PRs, git-data, push; `-preset-spec` adds the full GHES spec, heavy)
1. **state** — `<dir>/resources.json` rules: POST collection creates, GET item returns (404 before), list, PATCH, DELETE; `POST $B/__admin/resources` adds a rule, `DELETE $B/__admin/resources` resets
1. **git** — `git push` to `$B/<owner>/<repo>.git` is accepted (discarded; with `-git-store` kept in `<dir>/git/`, cloneable; `.git` optional; `DELETE $B/__admin/resources?git=true` resets state and repos before a rerun)
2. **rec** — record mode only: proxy to the real API, save the answer as a stub
3. **spec** — OpenAPI 3 / Swagger 2 operation in `<dir>/specs/` that has an explicit **example**
4. **llm** — the LLM invents the answer (fits the spec schema and status if the path is in a spec), then it is **saved as a stub** (`llm-*.json`), so the next identical request is instant and deterministic
5. **spec** — schema-generated data (LLM off)
6. **miss** — 404 JSON

Dashboard: `http://localhost:<port>/__ui/` (live traffic, headers/bodies, stubs, LLM switch).

## Start

```sh
go install github.com/tggo/mockapot/cmd/mockapot@latest
mockapot -dir mocks                                         # stubs + specs only
mockapot -dir mocks -llm -llm-hint "Google Calendar API v3" # + LLM
mockapot -dir mocks -record https://api.example.com         # capture real API
```

- `-llm` needs `LLM_BASE_URL`+`LLM_API_KEY`+`LLM_MODEL` (OpenAI-compatible), `CERBER_URL`+`CERBER_API_KEY`, or `ANTHROPIC_API_KEY` (env or a gitignored `.env` in the CWD). `-model` overrides the model. Different endpoints are generated in parallel, identical ones once.
- `-dir` per service is the norm: `~/code/<service>/mocks/` with `mappings/`, `__files/`, `specs/`. Commit stubs and specs; `requests.jsonl` is the full journal (gitignore it).
- Run it in the background and wait for `GET /__admin/status` to answer before sending traffic.

Point the service at it: base URLs → `http://localhost:8080`. Google Go clients: `option.WithEndpoint("http://localhost:8080/")` + `option.WithoutAuthentication()`. gRPC clients (Pub/Sub, Firestore) can NOT be mocked here — use the official emulators for those.

Base URL not configurable, or several APIs at once: `mockapot -dir mocks -proxy`, then run the service with `HTTPS_PROXY=http://localhost:8080` and trust `mocks/ca/ca.pem` (`NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, `SSL_CERT_FILE` on Linux, `curl --cacert`). Pin stubs with `"host"`. Details: `docs/proxy-mode.md` in the repo.

## First: read the instance guide

`curl -s $B/llm.md` (also `/llms.md`): the agent guide with this instance's live state filled in (base URL, mode, LLM on/off + model, loaded specs, stub count, request counts). It is the source of truth for the API below. Read it before acting.

## Admin API (`B=http://localhost:8080`)

| Call | What |
|---|---|
| `GET $B/__admin/status` | mode, uptime, stub count, specs, `llm{configured,on,hint,model}`, `counts` per source |
| `GET "$B/__admin/requests?source=miss&limit=50"` | journal, newest first; source ∈ stub, state, git, spec, llm, rec, miss, error. A miss has `hints`: nearest stubs and why each did not match |
| `GET $B/__admin/requests/{id}` | one entry: req/resp headers + bodies (≤64 KB), `mapping`, `detail`, `durationMs`, `llmMs` |
| `DELETE $B/__admin/requests` | clear in-memory journal + counters |
| `GET $B/__admin/events` | live SSE stream of entries (`curl -N`) |
| `GET $B/__admin/mappings` | `[{file, mapping}]` in match order |
| `POST $B/__admin/mappings` (WireMock JSON) | add stub → `{"file": "api-….json"}` |
| `DELETE $B/__admin/mappings/{file}` | delete a stub file |
| `POST $B/__admin/reload` | re-read `mappings/` and `resources.json` after editing files by hand |
| `GET $B/__admin/resources` | resource rules + every item created so far |
| `POST $B/__admin/resources[?mode=]` | add a resource rule; a taken name is 409 unless `?mode=replace` or `?mode=append` (another route to the same items) |
| `DELETE $B/__admin/resources` | forget created items (rules stay) |
| `GET $B/__admin/sessions` | with `-session <id>`: active session, its seed, all sessions and seeds (state, git repos and `events.jsonl` live in `<dir>/sessions/<id>/`, survive a restart) |
| `POST $B/__admin/sessions` `{"seed":"name","session_id":"run-1"}` | a clean copy of a seed, made active, no restart; save a seed with `POST $B/__admin/sessions/{id}/snapshot {"seed":"name"}`; `POST $B/__admin/sessions/reset` puts the active one back to its seed |
| `PUT $B/__admin/config` `{"llm":true,"hint":"…"}` | toggle LLM / change hint at runtime (409 if no key) |

Admin and `/__ui` calls are not journaled.

## Typical agent loops

**Why does the service fail locally?** Run the service against the mock, then:
```sh
curl -s "$B/__admin/requests?source=miss" | jq -r '.[] | "\(.method) \(.uri)"' | sort | uniq -c
```
Each line is an endpoint that needs a stub, a spec, or the LLM.

**Fix one endpoint with a stub:**
```sh
curl -s -X POST $B/__admin/mappings -d '{
  "request":  {"method":"GET","urlPath":"/v1/users/42"},
  "response": {"status":200,"jsonBody":{"id":42,"name":"Ada"}}}'
```
Supported matchers: `method` (or `ANY`), `url` (path+query exact), `urlPath`, `urlPattern`, `urlPathPattern` (regex, anchored), `headers` / `queryParameters` with `equalTo|contains|matches|doesNotMatch` or `{"absent":true}`, `priority` (lower wins, default 5). Response: `status`, `headers`, `body`, `jsonBody`, `base64Body` (binary), `bodyFileName` (in `__files/`, binary-safe). Binary journal bodies come as base64 with `reqBodyEnc:"base64"`. `bodyPatterns`: `equalTo|contains|matches`, `doesNotMatch`, `equalToJson`, `matchesJsonPath`, `equalToXml`, `matchesXPath` (SOAP/XML), `graphqlOperation` (GraphQL by operation name). Templating with `"transformers":["response-template"]`: `{{request.path.N}}`, `{{request.query.x}}`, `{{jsonPath request.body '$.name'}}`, `{{sha1 request.body}}`, `{{uuid}}`, `{{now}}`; full list in `$B/llm.md`. Webhooks: `"serveEventListeners":[{"name":"webhook","parameters":{"url":"http://localhost:3000/hook","jsonBody":{...},"delay":{"type":"fixed","milliseconds":500}}}]` calls the service back after the response (templated; journal source `webhook`). Delays `fixedDelayMilliseconds` / `delayDistribution` (uniform, or lognormal `{"type":"lognormal","median":80,"sigma":0.6}` for a real long tail) and `fault`; `-latency off|real|x3` (or `POST $B/__admin/latency`) disables or scales every delay; `"chaos":[{"rate":0.02,"status":429,"headers":{"Retry-After":"2"}}]` (or `fault`, `hang`) fails a share of requests, only with `-chaos on` (`-chaos-seed N` reproducible) (connection reset, empty response, broken chunk, random data) for timeout/retry tests. No WireMock scenarios; use prompt stubs instead: `{"group":"order-7","request":{...},"response":{"prompt":"pending until POST /orders/7/approve, then done","cache":true}}` — the LLM answers from the group's last 20 requests (needs `-llm`, nothing saved).

**Let the LLM fill the gaps, then freeze:** turn LLM on, exercise the service, review `llm-*.json` files in `mappings/` (fix any nonsense by hand + `reload`), commit them. Then run with LLM off — fully offline and deterministic.

**Capture a real API once:** `-record <base>` with real credentials in the service, exercise it, stop; the `rec-*.json` stubs replay offline. Scrub tokens/PII from recorded files before committing.

## Verify what the service sent

`curl -s -X POST $B/__admin/requests/count -d '{"method":"POST","urlPath":"/v1/charges"}'` → `{"count":N,"scanned":M}`; `/__admin/requests/find` returns the entries; `GET $B/__admin/requests/unmatched` lists misses. Same pattern syntax as a stub's `request`. Clear the journal before the step under test; only the last 500 requests are searched.

## Partial mocking

A stub with `"response": {"proxyBaseUrl": "https://api.real.com"}` (low `priority` like 10, broad `urlPathPattern`) sends everything it matches to the real API, unsaved (source `proxy`); specific stubs above it are mocked. `additionalProxyRequestHeaders` injects a real token, `removeProxyRequestHeaders` drops headers.

## HAR

Have traffic from a browser or mitmproxy? `mockapot -dir mocks -import-har session.har` (or `curl --data-binary @session.har $B/__admin/import/har`) makes one stub per call, like record mode; the answer lists skipped calls and why (body not saved, blocked, data: URL). `-har-host` / `?host=true` pins stubs to their host for `-proxy`. `curl $B/__admin/requests.har -o run.har` exports what the service sent.

## Gotchas

- LLM stubs match the **exact URL incl. query**; another query value = new LLM call + new file. Widen by editing the file to `urlPath` / `urlPathPattern`.
- Body matching only with `bodyPatterns` (see `$B/llm.md`); rec/llm stubs pin the body automatically. Unknown keys in a body pattern are rejected.
- LLM 5xx answers are not saved; other statuses are. The prompt is biased to success — a 4xx stub means the request was genuinely broken.
- LLM calls take ~2–12 s each (different endpoints run in parallel); the first run of a chatty service is slow, then everything is from stubs.
- macOS: with `CERBER_URL` on a LAN gateway, the binary falls back to public DNS when Local Network permission blocks the LAN address — no action needed.
