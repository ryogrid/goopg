#!/usr/bin/env bash
# What each of the 22 queries of tpch_all.sh costs: statements that the shards get, rows
# that they send, user instructions (in millions) of coordinator and shards. See README.md.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
usage() {
	cat >&2 <<'U'
usage: tpch_costs.sh
  COORD       the coordinator, host:port/database, set up by tpch_all.sh
  COORD_PID   its server process
  SHARD_PIDS  the server processes of the shards, "pid ..."
  SHARD_LOG   log of a PostgreSQL server that has all shards, with log_statement = 'all'
              and nobody else on it; without it statements are not counted
  RUNS        of which the cheapest counts, default 3
  QUERIES, PARTITIONWISE, SCHEMA, PGUSER  as in tpch_all.sh
It needs perf and the right to count the instructions of these processes.
U
	exit 2
}
[ $# = 0 ] && [ -n "${COORD:-}" ] && [ -n "${COORD_PID:-}" ] && [ -n "${SHARD_PIDS:-}" ] || usage
export COORD
out=$(mktemp -d)
counters=()
stop() {
	local p
	for p in "${counters[@]}"; do
		# One signal can come before perf listens to it.
		while kill -INT "$p" 2>/dev/null; do sleep .05; done
		wait "$p" 2>/dev/null || true
	done
	counters=()
}
trap 'stop; rm -rf "$out"' EXIT
# count starts counting and returns when perf has begun.
count() {
	local ack
	rm -f "$2" "$2.do" "$2.done"
	mkfifo "$2.do" "$2.done"
	perf stat -D -1 --control "fifo:$2.do,$2.done" -x, -e instructions:u -p "$1" -o "$2" >/dev/null 2>&1 &
	counters+=($!)
	echo enable >"$2.do"
	read -r ack <"$2.done"
}
millions() { awk -F, '/instructions/ { printf "%.0f", $1 / 1e6 }' "$1"; }

perf stat -e instructions:u -p "$COORD_PID,${SHARD_PIDS// /,}" -o "$out/try" true # fails here, with its reason, if it is not allowed
printf 'query\tstatements\trows\tcoordinator\tshards\n'
for n in ${QUERIES:-$(seq 22)}; do
	export QUERIES=$n
	"$here/tpch_all.sh" rows >/dev/null # caches and connections
	at=0
	[ -z "${SHARD_LOG:-}" ] || at=$(stat -c %s "$SHARD_LOG")
	coordinator= shards=
	for ((run = 0; run < ${RUNS:-3}; run++)); do
		count "$COORD_PID" "$out/coordinator"
		count "${SHARD_PIDS// /,}" "$out/shards"
		"$here/tpch_all.sh" rows >/dev/null
		stop
		c=$(millions "$out/coordinator") s=$(millions "$out/shards")
		[ -n "$shards" ] && [ $((c + s)) -ge $((coordinator + shards)) ] || { coordinator=$c shards=$s; }
	done
	statements=-
	[ -z "${SHARD_LOG:-}" ] || statements=$(tail -c +$((at + 1)) "$SHARD_LOG" | grep -cE 'LOG:  (statement|execute)' || true)
	[ "$statements" = - ] || statements=$((statements / ${RUNS:-3}))
	# Rows and those that a local filter removes, of each foreign scan in all its loops.
	rows=$("$here/tpch_all.sh" analyze | awk '
		/ -> |^[A-Z]/ { scan = 0 }
		/Foreign Scan/ && match($0, /actual rows=[0-9.]+ loops=[0-9]+/) {
			split(substr($0, RSTART, RLENGTH), f, /[= ]/); loops = f[5]; sum += f[3] * loops; scan = 1
		}
		scan && /Rows Removed by Filter:/ { sum += $NF * loops }
		END { printf "%.0f", sum }')
	printf 'Q%s\t%s\t%s\t%s\t%s\n' "$n" "$statements" "$rows" "$coordinator" "$shards"
done
