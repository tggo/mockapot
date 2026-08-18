# Deployed mode: a mock for shared test environments and load tests

Locally mockapot is a developer tool: it records, asks an LLM, and its admin
API changes stubs. In a shared dev environment or a load test it should
instead answer the same way every time, survive rolling deploys and report
what it did. `-serve` is that mode.

```sh
docker run -p 8080:8080 -v $PWD/mocks:/mocks:ro ghcr.io/tggo/mockapot -serve
```

## What -serve changes

| | default | `-serve` |
|---|---|---|
| Answers from | stubs, state, git, record, OpenAPI, LLM | stubs, state, git, OpenAPI |
| `-llm`, `-record`, `-import-har` | allowed | refused at start |
| Admin API reads (`GET /__admin/...`, dashboard, `POST /__admin/requests/count` and `/find`) | open | open |
| Admin API changes (`POST`, `PUT`, `DELETE`) | open | only with `-admin-token` (`Authorization: Bearer …`) |
| `requests.jsonl` | `<dir>/requests.jsonl` | none (set `-journal-file` to keep one) |

`-admin-token` (or env `MOCKAPOT_ADMIN_TOKEN`) also guards a normal instance when set.
Without a token the dashboard is read-only in `-serve`; with one, turn chaos or
latency on and off during a test:

```sh
curl -X POST -H "Authorization: Bearer $T" mock/__admin/chaos   -d '{"chaos":"on","seed":42}'
curl -X POST -H "Authorization: Bearer $T" mock/__admin/latency -d '{"latency":"x3"}'
```

## Probes and shutdown

- `GET /__health`: 200 while the process runs (liveness).
- `GET /__ready`: 200 once stubs are loaded, 503 from the moment SIGTERM arrives (readiness).

On SIGTERM: `/__ready` turns 503, after `-shutdown-delay` (default 0) the
listener closes, and requests in flight get up to `-shutdown-timeout` (default
25 s) to finish. In Kubernetes leave `-shutdown-delay` at 0 and give the pod a
`preStop` sleep instead: endpoints are removed while it runs. Keep
`preStop + -shutdown-timeout` under `terminationGracePeriodSeconds` (and under
a service mesh's drain duration, which cuts traffic first).

Measured: SIGTERM under 50 connections hammering a stub with a 500 ms delay →
all 350 in-flight requests answered 200, clean exit 0.58 s after the signal;
the remaining client errors were `connection refused` (new connections after
the listener closed), none were cut mid-request.

Open dashboards (the live feed) are closed when shutdown starts, so they do
not hold the process until the deadline. Proxy tunnels and simulated faults
take over their connection, so shutdown does not wait for them.

## Journal under load

Every kept request is copied (headers, bodies up to 64 KB) into the in-memory
journal, logged and sent to open dashboards. At tens of thousands of requests
per second keep a sample:

- `-journal-sample 0.01` keeps 1 % in the journal, the log and the dashboard;
- `-journal-sample 0` keeps none.

Counters in `/__admin/status` and everything in `/__metrics` stay exact. At most
16 dashboards stream at once; more get 503.

## Metrics

`GET /__metrics`, Prometheus text format:

```
mockapot_requests_total{source="stub",stub="orders.json",code="200"} 1520
mockapot_request_duration_seconds_bucket{source="stub",stub="orders.json",le="0.1"} 1388
mockapot_chaos_total{stub="orders.json"} 31
```

`source` is where the answer came from (`stub`, `state`, `spec`, `miss`, ...),
`stub` the mapping file, `code` the status (`fault` for a broken connection).
Duration includes injected delays, so the histogram shows the latency the
service under test saw.

## Latency and chaos for load tests

Stubs carry their own delays (`fixedDelayMilliseconds`, `delayDistribution`
uniform or lognormal) and failure rules (`chaos`); see `/llm.md`.

- `-latency off|real|x3` turns delays off or scales them (a degraded vendor);
- `-chaos on|x3` fires the chaos rules (off by default), `-chaos-seed` repeats a run.

## Kubernetes

`deploy/k8s/mockapot.yaml`: a ConfigMap with stubs mounted read-only at
`/mocks/mappings`, a Deployment with both probes, a `preStop` sleep,
Prometheus annotations and a read-only root filesystem, and a Service.

```sh
kubectl apply -f deploy/k8s/mockapot.yaml
```

Checked on kind (Kubernetes 1.37): the pod turns Ready, an in-cluster
`curl mockapot/v1/items` gets the stub, `/__metrics` counts it.

For more than a handful of stubs build them into an image instead of a ConfigMap:

```dockerfile
FROM ghcr.io/tggo/mockapot
COPY mocks/ /mocks/
```

## Numbers

One instance (see `docs/performance.md` for the method):

- in-process, one core: ~48 000 RPS on plain stubs, p99 under 3 ms;
- the container through Docker Desktop's port forwarding (macOS, 14 cores):
  ~50 000 RPS, p50 1.1 ms, p99 3.8 ms, with 200 stubs and `-journal-sample 0.01`;
- memory: ~15 MB in the container at rest; over 30 minutes of 5 000 RPS of
  hits plus 500 RPS of misses (~9.9 M requests, `-journal-sample 0.01`) it
  stayed between 19 and 23.5 MB with no upward trend (sampled every minute
  with `docker stats`).
