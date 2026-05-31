#!/bin/sh
# Statement coverage per package and in total; exits 1 if the total, or any
# single package, is below THRESHOLD (default 80). A package's figure is the
# share of its own statements run by any test (-coverpkg=./... counts code run
# from other packages' tests; most internal code is exercised from
# internal/server tests). COVER_SKIP: space-separated import paths exempt from
# the per-package check (for genuinely untestable packages); empty by default.
set -eu
THRESHOLD=${THRESHOLD:-80}
COVER_SKIP=${COVER_SKIP:-}
PROFILE=${PROFILE:-$(mktemp)}
go test -coverpkg=./... -coverprofile="$PROFILE" ./... >/dev/null
# Profile line: <file>:<start>,<end> <statements> <count>. The same block can
# appear once per test binary, so keep one entry per block (covered if any hit).
awk -v threshold="$THRESHOLD" -v skip="$COVER_SKIP" '
NR == 1 { next }  # "mode:" line
{
	block = $1
	n[block] = $2
	if ($3 > 0) hit[block] = 1
}
END {
	nskip = split(skip, skipped, " ")
	for (i = 1; i <= nskip; i++) skipset[skipped[i]] = 1
	for (b in n) {
		file = b; sub(/:.*/, "", file); sub(/\/[^\/]*$/, "", file)
		if (file !~ /\//) file = "."
		total[file] += n[b]; all += n[b]
		if (b in hit) { cov[file] += n[b]; allcov += n[b] }
	}
	bad = 0
	for (p in total) {
		pp = 100 * cov[p] / total[p]
		mark = ""
		if (pp < threshold && !(p in skipset)) { mark = "  <-- below threshold"; bad++ }
		printf "%-45s %6.1f%%  (%d/%d)%s\n", p, pp, cov[p], total[p], mark | "sort"
	}
	close("sort")
	pct = 100 * allcov / all
	printf "%-45s %6.1f%%  (%d/%d)\n", "TOTAL", pct, allcov, all
	fail = 0
	if (pct < threshold) {
		printf "FAIL: total coverage %.1f%% is below %d%%\n", pct, threshold
		fail = 1
	}
	if (bad > 0) {
		for (p in total) {
			pp = 100 * cov[p] / total[p]
			if (pp < threshold && !(p in skipset)) printf "FAIL: package %s coverage %.1f%% is below %d%%\n", p, pp, threshold | "sort"
		}
		close("sort")
		fail = 1
	}
	if (fail) exit 1
	printf "ok: total and every package coverage >= %d%% (total %.1f%%)\n", threshold, pct
}' "$PROFILE"
