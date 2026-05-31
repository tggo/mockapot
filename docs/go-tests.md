# mockapot in Go tests

`import "github.com/tggo/mockapot"` runs the mock inside a test, on an `httptest` port, with no binary to start. The mocks dir sits in `testdata/` and works as the test's cassette: stubs in `mappings/`, rules in `resources.json`, pushed repos in `git/`.

```go
func TestCreateRepo(t *testing.T) {
	m := mockapot.Start(t, "testdata/github",
		mockapot.Preset("github"),                 // adds the preset's files to testdata (never overwrites)
		mockapot.Record("https://api.github.com"), // used only with MOCKAPOT_RECORD=1
	)
	client := github.NewClient(nil).WithEnterpriseURLs(m.URL+"/api/v3/", m.URL)

	// ... exercise the code under test with client ...

	m.AssertCalled(t, "POST", "/api/v3/orgs/acme/repos")
	if n := m.Called("POST", "/api/v3/repos/acme/svc/pulls"); n != 1 {
		t.Fatalf("PRs opened: %d", n)
	}
}
```

| | Does |
|---|---|
| `go test ./...` | replay only: no network, no LLM, no latency or chaos. A request nothing answered (`miss` or `error`) fails the test with its method and path, unless `mockapot.AllowMisses()` |
| `MOCKAPOT_RECORD=1 go test ./...` | requests no stub answers go to the `Record` URL; each answer is saved as a stub in the testdata dir. Commit them with the test, after reading them: answers can carry tokens or personal data |
| state | replay serves a copy of the dir. Records the rules make (repos, PRs) and repos the test pushes are gone after the test, and testdata never changes. Each test starts from what the cassette holds |
| `m.Calls()` | every request, oldest first: method, URI, status, source, body |
| `m.Called`, `m.AssertCalled`, `m.AssertNotCalled` | by method and path, query ignored |

The server logs one line per request with the standard `log` package, so `go test -v` shows the traffic.

## Secrets and hooks

`Authorization`, `Cookie` and `Set-Cookie` are never saved. For tokens elsewhere (query, bodies, other headers) redact them, as vcrpy's `filter_sensitive_data` and Ruby VCR do:

```go
token := os.Getenv("GITHUB_TOKEN")
if token == "" {
	token = "fake-token" // CI replays: the code and Redact must get the same value
}
m := mockapot.Start(t, "testdata/github",
	mockapot.Record("https://api.github.com"),
	mockapot.Redact("<GITHUB_TOKEN>", token),
)
```

When recording, the value (and its URL-escaped forms) becomes `<GITHUB_TOKEN>` in the saved stub: its name, URL, request body, response headers and body. When replaying, the value in a request is turned into the placeholder before matching and the answer gets the value back, so the code under test sees what it saw live. `m.Calls()` shows requests with the placeholder.

`Redact` finds the value only as the client sent it, raw or URL-escaped. A server that sends it back in another form (decoded, base64, hashed) needs a hook. Read the saved stubs before committing.

| Hook | Runs | For |
|---|---|---|
| `BeforeSave(func(*Recording))` | recording, on each stub before it is written, after `Redact` | scrub what `Redact` cannot know, drop volatile fields |
| `BeforeLoad(func(*Recording))` | replay, on each stub of the test's copy as the test starts (testdata is not changed) | one test turns a saved answer into a 503, shifts dates |
| `BeforeResponse(func(*Recording))` | replay, on each answer, after the values are back | add a header, change one field per test |

`Recording` has `Method`, `URL` (path and query), `RequestBody`, `Status`, `Header` (response) and `Body` (response, text).
