#!/usr/bin/env bash
# A sharding cluster of two engines: a goopg shard and a PostgreSQL shard behind a
# goopg coordinator and behind a PostgreSQL one, compared with one PostgreSQL server
# that has the same tables. See README.md.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
usage() {
	cat >&2 <<'U'
usage: mixed.sh up | sql [NAME...] | tpch | times | failures | down

  up        make and start the four servers, each on 127.0.0.1:
              PORT      goopg, the coordinator
              PORT + 1  goopg, shard 1
              PORT + 2  PostgreSQL, shard 2
              PORT + 3  PostgreSQL, with the database "one" (the tables without
                        shards) and "coord" (the second coordinator)
  sql       run the scripts of internal/testport/testdata/fdwmixed on the three and
            show the differences (all scripts, or those named)
  tpch      the 22 queries of TPC-H: rows compared, then times
  times     only the times, of the queries QUERIES (all)
  failures  stop a shard in a query, in a write and at COMMIT
  down      stop the servers; the data stays

environment
  DATA      directory of the servers' data and of the results
  GOOPG     the goopg binary
  PGBIN     directory of the programs of PostgreSQL 18
  PORT      the first of the four ports (5614); PORTS="a b c d" names all
  SF        scale factor for tpch (0.1), SOURCE as in tpch_all.sh for a new one
  DB_LOCALE locale of the databases (that of initdb)
  ROUNDS    how often a query is timed (3)
U
	exit 2
}
[ $# -ge 1 ] || usage
DATA=${DATA:?see README.md} GOOPG=${GOOPG:?see README.md} PGBIN=${PGBIN:?see README.md} PORT=${PORT:-5614}
export PGUSER=postgres PGHOST=127.0.0.1 PATH=$PGBIN:$PATH
scripts=$repo/internal/testport/testdata/fdwmixed
PORTS=${PORTS:-$PORT $((PORT + 1)) $((PORT + 2)) $((PORT + 3))}
read -r coord shard1 shard2 single <<<"$PORTS"
out=$DATA/out variables=() N=${N:-} PG_OPTIONS=${PG_OPTIONS:-} SELF=${SELF:-} WAIT1=${WAIT1:-} WAIT2=${WAIT2:-}

ready() { for _ in $(seq 300); do pg_isready -q -p "$1" && return; sleep .1; done; echo "no server on port $1" >&2; exit 1; }
start_goopg() { # start_goopg PORT
	local d=$DATA/$1
	[ -d "$d" ] || "$GOOPG" init -D "$d" >/dev/null
	GOOPG_CG_UNIT=goopg-mixed-$1-$$ setsid "$repo/scripts/goopg-test-run.sh" "$GOOPG" start -D "$d" --listen "127.0.0.1:$1" >>"$d.log" 2>&1 &
	ready "$1"
}
start_pg() {
	local d=$DATA/$1
	[ -d "$d" ] || initdb -D "$d" -U postgres -A trust -E UTF8 --locale=C.UTF-8 >/dev/null
	pg_ctl -D "$d" -l "$d.log" -w -o "-p $1 -c listen_addresses=127.0.0.1 -c unix_socket_directories= ${PG_OPTIONS:-}" start >/dev/null
	ready "$1"
}
start() { if [ "$1" = "$shard1" ]; then start_goopg "$1"; else start_pg "$1"; fi; }
crash() { # without a checkpoint, and returns when the port is free
	if [ "$1" = "$shard1" ]; then
		kill -9 "$(head -1 "$DATA/$1/postmaster.pid")"
	else
		pg_ctl -D "$DATA/$1" -m immediate -w stop
	fi
	while pg_isready -q -p "$1"; do sleep .1; done
}
stop() {
	[ -d "$DATA/$1" ] || return 0
	if [ "$1" = "$coord" ] || [ "$1" = "$shard1" ]; then "$GOOPG" stop -D "$DATA/$1"; else pg_ctl -D "$DATA/$1" -m fast stop; fi >/dev/null 2>&1 || true
}
conn() { echo "host=127.0.0.1 port=$1 dbname=$2 user=postgres"; }
db() { # db PORT NAME: a new database
	psql -X -q -p "$1" -d postgres -c "set client_min_messages = warning" -c "drop database if exists $2" -c "create database $2 template template0 ${DB_LOCALE:+locale '$DB_LOCALE'}" -c "alter database $2 set timezone = 'UTC'"
}
# run_script ROLE NAME: NAME.sql on new tables. The roles are single (one PostgreSQL),
# pgpg (PostgreSQL before two PostgreSQL shards), pg and goopg (before both engines).
run_script() {
	local port=$single name=one vars=(-v one=on) shards= first=$shard1
	case $1 in
	pgpg) name=coord shards=mixed_r first=$single ;;
	pg) name=coord shards=mixed_p ;;
	goopg) port=$coord name=mixed shards=mixed_g ;;
	esac
	db "$port" "$name"
	if [ "$shards" ]; then
		db "$first" "$shards"
		db "$shard2" "$shards"
		vars=(-v one=off -v "db=$shards" -v "port1=$first" -v "port2=$shard2" -v "self=$(conn "$port" "$name")"
			-v "shard1=$(conn "$first" "$shards")" -v "shard2=$(conn "$shard2" "$shards")")
	fi
	vars+=("${variables[@]}")
	SELF="$(conn "$port" "$name")" WAIT1=$first WAIT2=$shard2
	[ "$shards" ] || WAIT1=$port WAIT2=$port
	psql -X -q -p "$port" -d "$name" "${vars[@]}" -f "$scripts/setup.sql" >"$out/$2.$1.setup" 2>&1 || { tail -5 "$out/$2.$1.setup"; return 1; }
	psql -X -a -p "$port" -d "$name" "${vars[@]}" -f - <"$scripts/$2.sql" 2>&1 | sed 's/^psql:<stdin>:[0-9]*: //; /^You are now connected to/d' |
		# psql may show a warning that follows an error before or after it.
		awk '/^WARNING:  no connection/ { held = held $0 "\n"; next } /^\\/ { printf "%s", held; held = "" } { print } END { printf "%s", held }' >"$out/$2.$1"
}
compare() { # compare WHAT A B
	if diff "$out/$2" "$out/$3" >"$out/$1.diff"; then echo "$1: equal"; else echo "$1: $(grep -c '^[<>]' "$out/$1.diff") lines differ, see $out/$1.diff"; fi
}

# The eight tables of TPC-H: on the single server, and hash partitioned over the two
# shards, which both coordinators use.
tpch() {
	local all=(env "SCHEMA=tpch_mixed" "SF=${SF:-0.1}" "ONE=127.0.0.1:$single/tpch" "SHARDS=127.0.0.1:$shard1/tpch_mixed 127.0.0.1:$shard2/tpch_mixed")
	local role t
	if [ "${SOURCE:-}" ]; then
		db "$single" tpch; db "$single" tpch_coord; db "$coord" tpch_coord; db "$shard1" tpch_mixed; db "$shard2" tpch_mixed
		"${all[@]}" bash "$here/tpch_all.sh" one
		"${all[@]}" "COORD=127.0.0.1:$coord/tpch_coord" bash "$here/tpch_all.sh" setup
		"${all[@]}" "COORD=127.0.0.1:$single/tpch_coord" bash "$here/tpch_all.sh" attach
	fi
	for t in orders lineitem partsupp customer; do
		for role in "$single/tpch" "$single/tpch_coord" "$coord/tpch_coord"; do
			psql -X -A -t -p "${role%/*}" -d "${role#*/}" -c "select '$t', count(*), sum(hashtextextended(t::text, 0)::numeric) from tpch_mixed.$t t"
		done | uniq | awk 'END { print $0, NR == 1 ? "(equal on the three)" : "DIFFERS" }'
	done
	for role in "$single" "$coord"; do
		echo "=== the coordinator on port $role against the single server"
		"${all[@]}" "COORD=127.0.0.1:$role/tpch_coord" bash "$here/tpch_all.sh" check || true
	done
}
tpch_times() {
	local role n r
	echo "=== best of ${ROUNDS:-3} in ms: the single server, the PostgreSQL coordinator, the goopg coordinator"
	uptime
	for n in ${QUERIES:-$(seq 22)}; do
		printf 'Q%s' "$n"
		for role in "$single/tpch" "$single/tpch_coord" "$coord/tpch_coord"; do
			{
				echo "set search_path = tpch_mixed; set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on; set max_parallel_workers_per_gather = 0;"
				printf '%s\n' '\o /dev/null' '\timing on'
				for r in $(seq "${ROUNDS:-3}"); do sed -n "/^-- Q$n\$/,/;\$/p" "$here/all.sql"; done
			} | psql -X -q -v ON_ERROR_STOP=1 -v fraction="$(awk -v sf="${SF:-0.1}" 'BEGIN { printf "%.10f", 0.0001 / sf }')" -p "${role%/*}" -d "${role#*/}" 2>&1 |
				awk '/^Time:/ { if (!n++ || $2 < b) b = $2 } /ERROR/ { e = 1 } END { printf "\t%s", e || !n ? "failed" : sprintf("%.0f", b) }'
		done
		echo
	done
}

# The scripts call back to stop a shard or to use a second session.
export MIXED="bash $here/mixed.sh control" N DATA GOOPG PGBIN PORTS PG_OPTIONS SELF WAIT1 WAIT2
case $1 in
up)
	mkdir -p "$out"
	start_goopg "$coord"
	start_goopg "$shard1"
	start_pg "$shard2"
	start_pg "$single"
	;;
sql)
	shift
	mkdir -p "$out"
	[ $# -gt 0 ] || set -- queries plans types writes transactions sessions
	for n; do
		for role in single pgpg pg goopg; do
			[ "$n/$role" = plans/single ] || run_script $role "$n"
		done
		[ "$n" != queries ] || compare "$n-shards" "$n.single" "$n.pgpg"
		compare "$n-goopg-shard" "$n.pgpg" "$n.pg"
		compare "$n-goopg-coordinator" "$n.pg" "$n.goopg"
	done
	;;
tpch)
	mkdir -p "$out"
	tpch
	tpch_times
	;;
times) tpch_times ;;
failures)
	mkdir -p "$out"
	for N in ${VICTIMS:-1 2}; do
		for how in ${HOW:-false-first false-second true-first}; do # parallel_commit, and when the shard is committed
			for role in pgpg pg goopg; do
				[ $role/$N != pgpg/1 ] || continue # there shard 1 is in the coordinator's server
				variables=(-v "n=$N" -v "m=$((3 - N))" -v "parallel=${how%-*}" -v "position=${how#*-}")
				run_script $role failures
				mv "$out/failures.$role" "$out/failures-$N-$how.$role"
			done
			[ "$N" = 1 ] || compare "failures-$N-$how-goopg-shard" "failures-$N-$how.pgpg" "failures-$N-$how.pg"
			compare "failures-$N-$how-goopg-coordinator" "failures-$N-$how.pg" "failures-$N-$how.goopg"
		done
	done
	;;
control) # for the scripts: control during|stopped|start|restart N, other SQL, behind N SQL, result
	port=$shard1
	[ "${3:-1}" = 1 ] || port=$shard2
	session() { psql -X -d "$SELF" -c "$1" 2>&1; }
	case $2 in
	other)
		session "$3"
		exit
		;;
	behind)
		[ "$3" = 1 ] && port=$WAIT1 || port=$WAIT2
		{
			session "$4" >"$out/behind" || true
			mv "$out/behind" "$out/behind.done"
		} </dev/null >/dev/null 2>&1 &
		for _ in $(seq 100); do
			[ "$(psql -X -A -t -p "$port" -d postgres -c "select count(*) from pg_stat_activity where wait_event_type = 'Lock'")" = 0 ] || exit 0
			sleep .1
		done
		echo "nothing waits on shard $3"
		exit
		;;
	result)
		for _ in $(seq 100); do [ -f "$out/behind.done" ] && break; sleep .1; done
		cat "$out/behind.done"
		rm "$out/behind.done"
		exit
		;;
	esac
	{
		case $2 in
		during)
			for _ in $(seq 300); do
				[ "$(psql -X -A -t -p "$port" -d postgres -c "select count(*) from pg_stat_activity where wait_event = 'PgSleep'")" = 0 ] || break
				sleep .1
			done
			crash "$port"
			;;
		stopped) while [ -e "$DATA/$port/postmaster.pid" ] && kill -0 "$(head -1 "$DATA/$port/postmaster.pid")" 2>/dev/null; do sleep .1; done ;;
		start)
			"$0" control stopped "$3"
			start "$port"
			;;
		restart)
			crash "$port"
			start "$port"
			;;
		esac
	} >>"$out/control.log" 2>&1
	;;
down) for p in "$coord" "$shard1" "$shard2" "$single"; do stop "$p"; done ;;
*) usage ;;
esac
