#!/usr/bin/env bash
# Memory over a long run: constant load on a hit and a miss, RSS sampled each 30 s.
# Usage: bench/soak.sh [duration=10m] [rps=5000]
set -euo pipefail
DUR=${1:-10m}; QPS=${2:-5000}; PORT=${PORT:-18301}
BIN=$(cd "$(dirname "$0")/.." && pwd)/bin/mockapot
WORK=$(mktemp -d); mkdir -p "$WORK/mappings"
for i in $(seq 0 199); do printf '{"request":{"method":"GET","urlPath":"/items/%d"},"response":{"status":200,"jsonBody":{"id":%d}}}' $i $i >"$WORK/mappings/a$i.json"; done
"$BIN" -dir "$WORK" -addr 127.0.0.1:$PORT >/dev/null 2>&1 & PID=$!
trap 'kill $PID $L1 $L2 2>/dev/null || true; rm -rf "$WORK"' EXIT
sleep 1
oha -z "$DUR" -q "$QPS" -c 32 --no-tui http://127.0.0.1:$PORT/items/199 >/dev/null 2>&1 & L1=$!
oha -z "$DUR" -q $((QPS/10)) -c 8 --no-tui http://127.0.0.1:$PORT/nothing >/dev/null 2>&1 & L2=$!
echo -e "t_s\trss_mb"
t=0; while kill -0 $L1 2>/dev/null; do echo -e "$t\t$(( $(ps -o rss= -p $PID) / 1024 ))"; sleep 30; t=$((t+30)); done
echo -e "$t\t$(( $(ps -o rss= -p $PID) / 1024 ))"
