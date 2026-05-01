# mockopot

Local mock server for running a service in isolation. One Go binary; each request is answered by the first source that can:

1. **Stub**: WireMock-format files in `mocks/mappings/*.json` (+ `mocks/__files/`). Hand-written, recorded or LLM-made.
2. **OpenAPI**: every spec in `mocks/specs/` (OpenAPI 3 or Swagger 2). Uses the spec example, else data generated from the schema (seeded by URL, so it's stable).
3. **LLM** (`-llm`): Claude Haiku via cerber invents the response (following the spec schema when there is one) and **saves it as a stub**, so the next identical request is instant and deterministic. Edit or delete the file to change it.
4. 404 with a JSON explanation.

```sh
make build
bin/mockopot -dir mocks                                         # stubs + specs
bin/mockopot -dir mocks -llm -llm-hint "Google Calendar API v3" # + LLM fallback
bin/mockopot -dir mocks -record https://api.github.com          # proxy real API, save stubs
curl localhost:8080/__admin/reload                              # re-read mappings after editing
```

`-llm` needs `CERBER_URL` and `CERBER_API_KEY` (env or a gitignored `.env`). Model: `-model claude-haiku-5-5`.

Point the service under test at it: base URL → `http://localhost:8080`, and for Google clients use `option.WithEndpoint(...)` + `option.WithoutAuthentication()`.

Supported WireMock subset: `method`, `url`, `urlPath`, `urlPattern`, `urlPathPattern`, header/query `equalTo|contains|matches`, `priority`; response `status`, `headers`, `body`, `jsonBody`, `bodyFileName`. No templating or scenarios.
