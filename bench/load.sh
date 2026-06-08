#!/usr/bin/env bash
# Load test of one mockapot instance with oha (https://github.com/hatoo/oha).
# Usage: bench/load.sh [duration=10s] [connections=64]
# Prints one line per case: stubs, case, RPS, p50, p99 (ms). Needs bin/mockapot (make build).
set -euo pipefail
DUR=${1:-10s}; CONN=${2:-64}; PORT=${PORT:-18300}
BIN=$(cd "$(dirname "$0")/.." && pwd)/bin/mockapot
WORK=$(mktemp -d); trap 'kill $PID 2>/dev/null || true; rm -rf "$WORK"' EXIT
URL=http://127.0.0.1:$PORT

mkstubs() { # $1 = number of plain stubs
  rm -rf "$WORK/m"; mkdir -p "$WORK/m/mappings"
  python3 - "$WORK/m/mappings" "$1" <<'PY'
import json, sys, os
d, n = sys.argv[1], int(sys.argv[2])
for i in range(n):
    json.dump({"request": {"method": "GET", "urlPath": f"/items/{i}"},
               "response": {"status": 200, "jsonBody": {"id": i, "name": "item"}}},
              open(os.path.join(d, f"a{i:05d}.json"), "w"))
json.dump({"request": {"method": "POST", "urlPath": "/orders", "bodyPatterns": [{"equalToJson": {"sku": "A1", "qty": 2}, "ignoreExtraElements": True}]},
           "response": {"status": 201, "jsonBody": {"ok": True}}}, open(os.path.join(d, "z1.json"), "w"))
json.dump({"request": {"method": "GET", "urlPathPattern": "/users/[0-9]+"},
           "response": {"status": 200, "body": "{\"id\":\"{{request.path.1}}\"}", "transformers": ["response-template"]}},
          open(os.path.join(d, "z2.json"), "w"))
PY
}

start() {
  "$BIN" -dir "$WORK/m" -addr 127.0.0.1:$PORT >"$WORK/log" 2>&1 & PID=$!
  for _ in $(seq 50); do curl -sf $URL/__admin/status >/dev/null && return; sleep 0.1; done
  echo "mockapot did not start"; cat "$WORK/log"; exit 1
}
stop() { kill $PID; wait $PID 2>/dev/null || true; }

run() { # $1 stubs, $2 case, rest = oha args
  local n=$1 name=$2; shift 2
  oha -z "$DUR" -c "$CONN" --no-tui --output-format json "$@" 2>/dev/null | python3 -c "
import json, sys
d = json.load(sys.stdin); s = d['summary']; p = d['latencyPercentiles']
codes = d.get('statusCodeDistribution', {})
print(f\"$n\t$name\t{s['requestsPerSec']:.0f}\t{p['p50']*1000:.2f}\t{p['p99']*1000:.2f}\t{codes}\")"
}

printf 'stubs\tcase\trps\tp50_ms\tp99_ms\tstatus\n'
for n in 10 200 1000; do
  mkstubs $n; start
  run $n hit-first $URL/items/0
  run $n hit-last  $URL/items/$((n-1))
  run $n equalToJson -m POST -T application/json -d '{"sku":"A1","qty":2,"note":"x"}' $URL/orders
  run $n template  $URL/users/42
  run $n miss      $URL/nothing/here
  if [ $n = 200 ]; then # an open dashboard: one SSE client receiving every entry
    curl -sN $URL/__admin/events >/dev/null & SSE=$!
    run $n hit-last+sse $URL/items/$((n-1))
    kill $SSE
  fi
  stop
done
