# mockapot

Local mock server for running a service in isolation. One Go binary; each request is answered by the first source that can:

1. **Stub**: WireMock-format files in `mocks/mappings/*.json` (+ `mocks/__files/`). Hand-written, recorded or LLM-made.
1. **Presets**: `-preset github` writes stateful repos/PRs and templated git-data stubs into the mocks dir (never overwriting); `-preset-spec` adds the GHES OpenAPI spec for all other endpoints (12 MB, ~160 MB RAM after a ~650 MB load peak). Notes and measurements: `docs/github-preset.md`. Vendor presets `amplitude`, `appsflyer`, `esputnik`, `google-analytics-admin`, `intercom`, `onesignal` are stubs written from public docs (real hosts for proxy mode, `/<preset>/...` base path otherwise, estimated latency, documented 429 chaos): `docs/vendor-presets.md`.
1. **Miss hints**: a 404 lists the 3 nearest stubs and why each did not match (method, path, header, query, body), in the response, the journal and the dashboard.
1. **State**: rules in `mocks/resources.json` make collections stateful (POST creates, GET returns, 404 before, conflict on repeat, list, PATCH, DELETE). Rules can filter and page lists, wrap them (`{total_count, items}`) and add action endpoints that change an item (`PUT …/merge`); the GitHub preset uses this for PR merge and reviews, issues, comments, labels, rulesets, Actions runs, deployments and check runs, and with `-git-store` reads branches, compare, PR files and real shas from the pushed repo. Admin: `GET|POST|DELETE /__admin/resources`.
1. **Git**: `git push` to `/<owner>/<repo>.git` works out of the box (pack accepted and discarded). `-git-store` keeps pushes in bare repos under `mocks/git/` (needs `git`), so they can be cloned or inspected with `git log`; `.git` in the URL is optional, `DELETE /__admin/git` wipes them between runs. With `-git-store` GitHub's git-data REST (blobs, trees, commits, refs), the commits list and contents also work on those repos, so a PR built through the API leaves a real branch.
2. **OpenAPI**: every spec in `mocks/specs/` (OpenAPI 3 or Swagger 2). Uses the spec example, else data generated from the schema (seeded by URL, so it's stable).
3. **OpenAPI example**: an explicit `example` in the spec beats the LLM.
4. **LLM** (`-llm`): an LLM (any OpenAI-compatible endpoint or Anthropic) invents the response (following the spec schema when there is one) and **saves it as a stub**, so the next identical request is instant and deterministic. Edit or delete the file to change it.
5. Schema-generated data (LLM off), else 404 with a JSON explanation.

Deployed mode (`-serve`) for shared test environments and load tests: stubs only, admin read-only unless `-admin-token`, `/__health` and `/__ready`, graceful shutdown, `-journal-sample`, Prometheus `/__metrics`, a 25 MB image `ghcr.io/tggo/mockapot` and a Kubernetes example: `docs/deploy.md`. Measured throughput and memory: `docs/performance.md`.

Record mode (`-record <url>`) sits right after stubs: unknown requests go to the real API and are saved.

Proxy mode (`-proxy`): the service keeps its real URLs and gets `HTTPS_PROXY=http://localhost:8080` plus trust in a CA mockapot makes on first start (`mocks/ca/ca.pem`, never committed). Stubs can be pinned with `"host"`; `-record proxy` records from the host each request was meant for. How to trust the CA in curl, Go, Node, Python, Java and Docker: `docs/proxy-mode.md`.

```sh
go install github.com/tggo/mockapot/cmd/mockapot@latest   # or a binary from GitHub Releases, or: make build → bin/mockapot
bin/mockapot -dir mocks                                         # stubs + specs
bin/mockapot -dir mocks -llm -llm-hint "Google Calendar API v3" # + LLM fallback
bin/mockapot -dir mocks -record https://api.github.com          # proxy real API, save stubs
curl -X POST localhost:8080/__admin/reload                              # re-read mappings after editing
```

`-llm` needs one provider (env or a gitignored `.env`), first match wins:
- `LLM_BASE_URL` + `LLM_API_KEY` + `LLM_MODEL`: any OpenAI-compatible `/v1/chat/completions` (OpenAI, OpenRouter, vLLM, llama.cpp, Ollama; the key may be empty for local servers);
- `CERBER_URL` + `CERBER_API_KEY`: an Anthropic-compatible `/v1/messages` gateway such as [cerber](https://github.com/tggo/cerber) (a LAN gateway falls back to public DNS when macOS blocks LAN access);
- `ANTHROPIC_API_KEY` (optional `ANTHROPIC_BASE_URL`): Anthropic directly, or any Anthropic-compatible proxy.

No gateway is required: use a provider directly, or put [LiteLLM](https://github.com/BerriAI/litellm) in front of any model and point `LLM_BASE_URL` (OpenAI format) or `ANTHROPIC_BASE_URL` at it.

`-model` overrides the model (Anthropic default `claude-haiku-5-5`). Different unknown endpoints are generated in parallel; identical requests wait for the first and get its saved stub.

Several APIs in one run: `-preset github,intercom,onesignal` serves each under `/<preset>/` on one port, `-preset intercom:8081` gives a preset its own port with the vendor's paths, or `-proxy` keeps the real hosts; see [docs/several-services.md](docs/several-services.md). The dashboard labels each request with the preset that answered.

State that survives a restart: every run is a session (a new `auto-<time>` one, or `-session <id>` to restore one) that keeps the records, the pushed git repos and a log of every change in `<dir>/sessions/<id>/`; save it as a seed and start clean copies from it with `POST /__admin/sessions` instead of re-running setup scripts. See [docs/sessions.md](docs/sessions.md).

In Go tests: `m := mockapot.Start(t, "testdata/github", mockapot.Preset("github"))` serves the testdata dir on an `httptest` port, fails the test on a request nothing answered, and with `MOCKAPOT_RECORD=1` records unknown calls from the real API into testdata (VCR). See [docs/go-tests.md](docs/go-tests.md).

Point the service under test at it: base URL → `http://localhost:8080`, and for Google clients use `option.WithEndpoint(...)` + `option.WithoutAuthentication()`.

Supported WireMock subset: `proxyBaseUrl` (+ `additionalProxyRequestHeaders`, `removeProxyRequestHeaders`) for partial mocking, `method`, `url`, `urlPath`, `urlPattern`, `urlPathPattern`, header/query `equalTo|contains|matches|doesNotMatch|absent`, `priority`; response `status`, `headers`, `body`, `jsonBody`, `base64Body` (binary), `bodyFileName` (binary-safe). Non-text request/response bodies are journaled as base64 (`reqBodyEnc`/`respBodyEnc`) and shown as a hex dump in the dashboard. `bodyPatterns`: `equalTo|contains|matches`, `equalToJson` (+`ignoreExtraElements`, `ignoreArrayOrder`), `matchesJsonPath`, `doesNotMatch`, `equalToXml`, `matchesXPath` (XPath 1.0), and mockapot's `graphqlOperation`. Response templating with `"transformers":["response-template"]`: `{{request.path.N}}`, `{{request.query.x}}`, `{{jsonPath request.body '$.x'}}`, `{{sha1 ...}}`, `{{uuid}}`, `{{now}}`. Webhooks after a response (`serveEventListeners` with `"name": "webhook"`, templated url/headers/body, fixed or uniform delay; journaled as source `webhook`). Delays (`fixedDelayMilliseconds`, uniform or lognormal `delayDistribution`; `-latency off|real|x3` or `POST /__admin/latency` turns them off for unit tests or stretches them for a slow-vendor test) and faults (`CONNECTION_RESET_BY_PEER`, `EMPTY_RESPONSE`, `MALFORMED_RESPONSE_CHUNK`, `RANDOM_DATA_THEN_CLOSE`) for timeout and retry tests. Chaos rules (`"chaos": [{"rate": 0.02, "status": 429, "headers": {"Retry-After": "2"}}]`) fail a share of requests with a status, a fault or a hang; off unless started with `-chaos on|x<N>` (`-chaos-seed` for a reproducible sequence, `POST /__admin/chaos` at run time). No WireMock scenarios: instead, prompt stubs (`"response": {"prompt": "…"}` + `"group"`) let the LLM answer from the group's request history (see `/llm.md`).

## Dashboard and admin API

`http://localhost:8080/__ui/`: live traffic (SSE), request and response headers and bodies, which source answered and which stub file, timings including LLM ms, a stubs tab (view/add/delete, "pin as stub"), and an LLM on/off switch with a hint field. Keys: `/` filter, `j`/`k` move.

Every request is also appended to `<dir>/requests.jsonl`; the last 500 are kept in memory.

| Call | What |
|---|---|
| `GET /__admin/ca.pem` | proxy mode: the CA certificate to trust |
| `GET /__admin/status` | mode, counts per source, specs, LLM config |
| `GET /__admin/requests?source=&limit=` | journal, newest first |
| `GET /__admin/requests/{id}` | one entry with headers and bodies |
| `POST /__admin/requests/count`, `/find` | WireMock-style verification: a request pattern → count or entries (in-memory journal only) |
| `GET /__admin/requests/unmatched` | requests nothing answered |
| `GET /__admin/requests.har`, `POST /__admin/import/har` | journal as HAR; HAR (DevTools, mitmproxy, Charles) → stubs. CLI: `-import-har file.har [-har-host]` |
| `DELETE /__admin/requests` | clear the journal |
| `GET /__admin/events` | live SSE |
| `GET/POST /__admin/mappings`, `DELETE /__admin/mappings/{file}` | stubs |
| `POST /__admin/reload` | re-read mappings from disk |
| `PUT /__admin/config` `{"llm":bool,"hint":"…"}` | runtime LLM switch |

Agent guide: `GET /llm.md` (or `/llms.md`) serves `internal/server/llms.md` with the instance's live state filled in.

Agent skill: `skill/SKILL.md` is a Claude Code skill; symlink the folder into `~/.claude/skills/mockapot/` to use it.

## Development

```sh
make test   # go test ./...
```

Requires Go 1.27+ (`git` only for `-git-store`).

## License

MIT, see `LICENSE`.
