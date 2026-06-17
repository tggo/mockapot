# Performance

Measured to know whether mockapot can stand in for an API during a load test
without becoming the bottleneck itself.

Machine: Apple M4 Max (14 cores), macOS, Go 1.27.4, load tool [oha](https://github.com/hatoo/oha) 1.17.0
running on the same machine (so it competes with mockapot for CPU: real
numbers on a separate box are higher). Every request goes through the full
path: journal, dashboard feed, log line.

## Load (bench/load.sh)

`make build && bench/load.sh 8s 64`: 8 s per case, 64 connections. Stubs are
`GET /items/<i>`; "hit-last" is the last one in the list, so every stub is
scanned.

| stubs | case | RPS | p50 ms | p99 ms |
|---:|---|---:|---:|---:|
| 10 | hit-first | 81 950 | 0.93 | 2.95 |
| 10 | equalToJson body | 72 774 | 0.99 | 3.01 |
| 10 | response template | 77 656 | 0.94 | 2.89 |
| 10 | miss (404 with hints) | 57 037 | 1.15 | 8.90 |
| 200 | hit-last | 83 416 | 0.93 | 2.70 |
| 200 | hit-last, dashboard open (SSE) | 74 226 | 0.99 | 2.98 |
| 200 | equalToJson body | 79 596 | 0.99 | 2.63 |
| 200 | miss | 42 976 | 1.21 | 9.46 |
| 1000 | hit-last | 84 186 | 0.93 | 2.60 |
| 1000 | response template | 73 166 | 0.96 | 3.29 |
| 1000 | miss | 15 489 | 2.78 | 21.92 |

One core (`GOMAXPROCS=1`, 200 stubs, hit-last): **48 000 RPS**, p99 2.6 ms.
Four cores: 97 000 RPS.

## Memory (bench/soak.sh)

`bench/soak.sh 10m 5000`: 200 stubs, 5 000 RPS on a hit plus 500 RPS of
misses for 10 minutes (~3.3 M requests). RSS stays at 33–36 MB from the first
minute to the last: the journal is a fixed-size ring, nothing grows with traffic.

## In-process cost (go test -bench)

`go test ./internal/server -run '^$' -bench . -benchtime 2000x`: one request
through `ServeHTTP` without the network.

| stubs | case | µs/op before | µs/op now | allocs/op now |
|---:|---|---:|---:|---:|
| 10 | hit | 6 | 6 | 42 |
| 1000 | hit-last | 39 | 11 | 42 |
| 1000 | template (query string) | 53 | 11 | 52 |
| 1000 | miss | 474 | 311 | 6 125 |
| 10 | 10 regex stubs, hit-last | 33 | 3 | 49 |
| 200 | 200 regex stubs, hit-last | 378 | 15 | 244 |
| 1000 | 1000 regex stubs, hit-last | 1 997 | 67 | 1 063 |

"now" is after compiled patterns are cached and the request URI is built once
per request instead of once per stub (hot spots 1 and 2 below).

## Hot spots (pprof)

`go test ./internal/server -run '^$' -bench 'BenchmarkServe/stubs=1000/<case>$' -benchtime 3s -cpuprofile cpu.prof`, then `go tool pprof -top`:

1. **Fixed.** **Regex stubs compiled their pattern on every request** (`fullMatch` →
   `regexp.Compile`). With 1000 `urlPathPattern` stubs a request costs 2 ms
   (~500 RPS per core). Worth fixing: cache compiled patterns. Biggest win.
2. **Fixed.** **`r.URL.RequestURI()` was rebuilt for every stub** in `matches`
   (`url.escape` + string concat; allocations grow with the stub count when the
   URL has a query). Worth fixing: compute once per request. Small change.
3. **Misses rank every stub** (`Nearest` → `levenshtein` for each one):
   0.5 ms per miss at 1000 stubs, 15 000 RPS. Acceptable for a mock (misses
   are bugs in the test setup), but under load a flood of misses costs CPU.
   Worth an option to skip hints (deployed mode), not a rewrite.

Not worth fixing now: the linear scan itself. A plain `urlPath` hit at the end
of 1000 stubs is 39 µs and the load test shows no RPS difference between 10
and 1000 stubs; an index by method+path only pays off after the two fixes above.

## Verdict

For a load test of one service, one mockapot instance on one core answers
~48 000 RPS with p99 under 3 ms for plain and body-matched stubs, and memory
is flat. With the pattern cache, 1000 regex stubs cost 67 µs per request.
