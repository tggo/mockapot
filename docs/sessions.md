# Sessions: state that survives a restart, and seeds

Every run keeps its state on disk: the records the resource rules make (repos, PRs, comments, reviews), the pushed git repos and a log of every change.

- **Without `-session`** a run gets a new session `auto-<date>-<time>` and the log says how to come back to it: `restore this run later: -session auto-20261207-124310`. The newest 20 auto sessions are kept, older ones are deleted at start.
- **With `-session <id>`** an existing session is restored, a missing one is made (empty, or from `-seed`).
- **With `-serve`** (shared deployed instances) there is no session unless you pass `-session`: the state stays in memory as before.

```sh
mockapot -dir mocks -preset github -session sandbox
```

```
mocks/sessions/sandbox/state/resources.state.json   resource records, rewritten after every change (write + rename, so a kill leaves the last complete state)
mocks/sessions/sandbox/git/                         the session's git-store: pushed bare repos (-session turns -git-store on)
mocks/sessions/sandbox/events.jsonl                 every change in order, with its time
mocks/sessions/sandbox/session.json                 {seed, created}
mocks/seeds/<name>/{state,git}/                     a saved starting point
```

Start again with the same `-session sandbox` (any `-addr`) and `GET /repos/...`, `/pulls` and `git clone` answer exactly as before.

**Links in restored records keep their old host.** `{{host}}` in `resources.json` (`clone_url`, `html_url`, `url`) is filled in when a record is created, with the Host the client called, and saved as text. After a restart on another `-addr` those links still point at the old `host:port`. Run sessions with `-public-host <host:port>` (the address clients will use every time), so the links are the same on every start; `mockapot` prints a warning when it restores a session without `-public-host`.

**Restore reads the saved state, it does not replay `events.jsonl`.** A replay would hand out new uuids, shas and timestamps, so clients would see different objects than before the restart. `events.jsonl` records how the state came about: one line per call that changed something (not GET or HEAD, answered by a resource rule, the GitHub glue or git-store, status below 400; a `git push` is a `POST …/git-receive-pack` line). Read it when a test went wrong.

```json
{"time":"2026-12-07T10:35:52.81Z","method":"POST","uri":"/api/v3/repos/acme/infra/pulls","status":201,"source":"state","rule":"github-pulls","note":"created /api/v3/repos/acme/infra/pulls/1"}
```

## Seeds instead of setup scripts

Build the starting state once (template repos, IaC repo, records), save it as a seed, then start every run from it:

```sh
B=http://localhost:8080
./reset-and-seed.sh && ./mock-setup.sh                       # once, in session "sandbox"
curl -s -X POST $B/__admin/sessions/sandbox/snapshot -d '{"seed":"github-example"}'

curl -s -X POST $B/__admin/sessions -d '{"seed":"github-example","session_id":"run-42"}'   # a clean copy, no restart
mockapot -dir mocks -preset github -session run-43 -seed github-example                  # or on start
```

A seed holds the records and the git repos. Rules and stubs (`resources.json`, `mappings/`) belong to the mocks dir and are the same for every session. Sessions made from one seed are copies and do not see each other. `-seed` only applies when the session is new: a session that already exists keeps its own state.

## Admin API

| Call | Does |
|---|---|
| `GET /__admin/sessions` | `{active, seed, sessions: [{id, seed, created, events, active}], seeds: [...]}` |
| `POST /__admin/sessions` `{session_id?, seed?}` | makes a session (from the seed, or empty) and switches to it; 409 if the id is taken; the id defaults to a timestamp |
| `POST /__admin/sessions/{id}/switch` | makes an existing session the active one |
| `POST /__admin/sessions/reset` | the active session back to its seed (or empty); its events start over |
| `POST /__admin/sessions/{id}/snapshot` `{seed?}` | saves the session's records and repos as a seed (name defaults to the id); 409 if it exists, unless `?replace=true` |
| `DELETE /__admin/sessions/{id}` | deletes a session; 409 for the active one |
| `DELETE /__admin/seeds/{name}` | deletes a seed |

Without `-session` these answer 409 (`GET` gives an empty list). A switch, reset or snapshot waits for the requests in flight and holds new ones until it is done, so no request sees half of one session and half of another. The dashboard shows the active session and its seed under the header, with **reset to seed** (click twice) and **snapshot**.

`DELETE /__admin/resources[?git=true]` still clears the active session's records (and repos) without touching its seed.
