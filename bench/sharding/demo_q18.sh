#!/usr/bin/env bash
# TPC-H Q18 at scale factor 1 on one machine and on two: goopg as coordinator, PostgreSQL servers with
# postgres_fdw behind it, orders and lineitem hash partitioned over them. The *_repl steps repeat the
# comparison with customer on both machines, so that a whole partition of Q18 is a view on its shard
# and the coordinator holds only the catalog. See README.md.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
usage() {
	cat >&2 <<'U'
usage: demo_q18.sh all | start | load | calibrate | setup | plans | run | repl | calibrate_repl | setup_repl | plans_repl | run_repl | stop | drop

  all        every step from start to run, which can also be called one by one
  start      a PostgreSQL server and a goopg coordinator on this machine
  load       all rows into the local PostgreSQL, hash partitioned
  calibrate  measure both machines, and choose how many partitions the other one gets
  setup      copy these partitions to the other machine; the tables of the coordinator
  plans      EXPLAIN (ANALYZE, VERBOSE) of the query, on one machine and on two
  run        the times of both, in turns, and a comparison of their rows
  repl       calibrate_repl, setup_repl, plans_repl and run_repl; needs start and load first
  calibrate_repl  like calibrate, for the query of one partition with customer on both machines
  setup_repl copy the partitions and customer to the other machine; old and repl schemas
  plans_repl the plans of the repl query on one machine and on two, and of one partition
  run_repl   the times of one/two machines, with and without customer on both, in turns
  stop       stop the two local servers
  drop       stop, remove their directories, and drop the database on the other machine

environment
  REMOTE           host:port of the PostgreSQL server on the other machine (needed)
  REMOTE_USER      its user, who can create a database ($USER)
  REMOTE_PASSWORD  its password; without it ~/.pgpass is used
  REMOTE_DB        the database that is created there (tpch_demo)
  SOURCE           a PostgreSQL database with the TPC-H tables, only read (127.0.0.1:65432/tpch)
  SOURCE_USER, SOURCE_PASSWORD   (tpch, tpch)
  MAXKEY           orders up to this key; 6000000 is scale factor 1 (6000000)
  PARTS            number of partitions; each has a connection and a process of its own (16)
  REMOTE_PARTS     partitions for the other machine, instead of what calibrate finds
  REMOTE_PARTS_REPL  the same for the repl steps, instead of what calibrate_repl finds
  RUNS             measured runs of each configuration (15)
  PGBIN            bin directory of PostgreSQL 18 with postgres_fdw; built from ./postgres if not set
  GOOPG            the goopg binary; built from this tree if not set
  PG_PORT, COORD_PORT   local ports (5611, 5612)
  WORK             directory for all of it, about 3 GB (tmp/sharding-demo)
U
	exit 2
}
say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
die() { echo "$*" >&2; exit 1; }

[ $# = 1 ] || usage
: "${REMOTE:?host:port of the other PostgreSQL server; without an argument the script prints its usage}"
[[ $REMOTE =~ ^([^:/]+):([0-9]+)$ ]] || die "REMOTE has to be host:port"
rhost=${BASH_REMATCH[1]} rport=${BASH_REMATCH[2]}
SOURCE=${SOURCE:-127.0.0.1:65432/tpch} SOURCE_USER=${SOURCE_USER:-tpch} SOURCE_PASSWORD=${SOURCE_PASSWORD:-tpch}
[[ $SOURCE =~ ^(.+):([0-9]+)/([^/]+)$ ]] || die "SOURCE has to be host:port/database"
shost=${BASH_REMATCH[1]} sport=${BASH_REMATCH[2]} sdb=${BASH_REMATCH[3]}
REMOTE_USER=${REMOTE_USER:-$USER} REMOTE_DB=${REMOTE_DB:-tpch_demo}
MAXKEY=${MAXKEY:-6000000} PARTS=${PARTS:-16} RUNS=${RUNS:-15}
PG_PORT=${PG_PORT:-5611} COORD_PORT=${COORD_PORT:-5612} WORK=${WORK:-$repo/tmp/sharding-demo}
[[ $MAXKEY$PARTS$RUNS$PG_PORT$COORD_PORT =~ ^[0-9]+$ ]] || die "MAXKEY, PARTS, RUNS and the ports are numbers"
[[ $REMOTE_DB =~ ^[a-z_][a-z0-9_]*$ && $REMOTE_DB != postgres ]] || die "REMOTE_DB has to be a plain lower case name, not postgres"
last=$((PARTS - 1))
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
export PGCONNECT_TIMEOUT=10
. "$here/common.sh" # the columns of the tables, literal(), names()

# The password goes to psql and to the coordinator in a file, not in an argument or a user mapping.
if [ -n "${REMOTE_PASSWORD:-}" ]; then
	(umask 077; printf '%s:%s:*:%s:%s\n' "$rhost" "$rport" "$REMOTE_USER" "$REMOTE_PASSWORD" >"$WORK/pgpass")
	export PGPASSFILE=$WORK/pgpass
fi

find_pg() { # PostgreSQL without assertions: with them this machine would look slower than it is
	if [ -z "${PGBIN:-}" ]; then
		PGBIN=$WORK/pg/bin
		if [ ! -x "$PGBIN/postgres" ] || ! ls "$WORK"/pg/lib/postgresql/postgres_fdw.* >/dev/null 2>&1; then
			say "building PostgreSQL from ./postgres into $WORK/pg"
			rm -rf "$WORK/src"
			mkdir -p "$WORK/src"
			git -C "$repo/postgres" archive HEAD | tar -x -C "$WORK/src"
			(cd "$WORK/src" && ./configure --prefix="$WORK/pg" CFLAGS=-O2 && make -s -j"$(nproc)" && make -s install &&
				make -s -C contrib/postgres_fdw install) >"$WORK/build.log" 2>&1 || die "failed, see $WORK/build.log"
			rm -rf "$WORK/src"
		fi
	fi
	export PATH=$PGBIN:$PATH
}
find_goopg() {
	[ -z "${GOOPG:-}" ] || return 0
	GOOPG=$WORK/goopg
	(cd "$repo" && go build -o "$GOOPG" ./cmd/goopg)
}

sql() { psql -X -q -v ON_ERROR_STOP=1 "$@"; }
local_pg() { sql -h 127.0.0.1 -p "$PG_PORT" -U postgres -d postgres "$@"; }
coord() { sql -h 127.0.0.1 -p "$COORD_PORT" -U postgres -d postgres "$@"; }
remote_pg() { sql -h "$rhost" -p "$rport" -U "$REMOTE_USER" -d "$REMOTE_DB" "$@"; }
remote_admin() { sql -h "$rhost" -p "$rport" -U "$REMOTE_USER" -d postgres "$@"; }
wait_all() { # wait for the processes given; fails if one failed
	local p
	for p; do wait "$p"; done
}

# Q18 as in the specification.
q18="select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, sum(l_quantity)
from customer, orders, lineitem
where o_orderkey in (select l_orderkey from lineitem group by l_orderkey having sum(l_quantity) > 300)
  and c_custkey = o_custkey and o_orderkey = l_orderkey
group by c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice
order by o_totalprice desc, o_orderdate limit 100"
# The same rows from a form that postgres_fdw can send. It does not send a join with a grouped subquery, so that is a
# view on each shard, order_qty; its sum is that of the outer query, which has the same groups. And the keys of the
# few customers are sent as an array, else all customers would be fetched.
q18_shards="with big as materialized (
  select o_custkey, o_orderkey, o_orderdate, o_totalprice, qty from orders, order_qty where qty > 300 and o_orderkey = l_orderkey)
select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty as sum
from big, customer where c_custkey = o_custkey and c_custkey = any (array(select o_custkey from big))
order by o_totalprice desc, o_orderdate limit 100"
# With customer on both machines the whole of Q18 for one partition is a view on its shard (q18_r, made by
# setup_repl), and the coordinator only merges the rows of the partitions and takes the first 100. Its one
# table, q18_parts, is partitioned by o_orderkey over those views; goopg holds no rows at all. The
# MATERIALIZED CTE keeps the sort and the limit out of the scans, so the partitions are an Append of
# asynchronous foreign scans that run at the same time; without it the planner may put a Merge Append
# under the sort and fetch the partitions one after the other. The rows fetched are the same either way
# (every row of every view), and this is the form the calibrate_repl probe measures one partition of.
q18_repl="with big as materialized (
  select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from q18_parts)
select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty as sum
from big order by o_totalprice desc, o_orderdate limit 100"
settings="set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on;"
# For PostgreSQL without a coordinator: as many processes as the coordinator uses, by parallel query.
settings_alone="$settings set work_mem = '64MB'; set max_parallel_workers_per_gather = $PARTS; set max_parallel_workers = $PARTS; set parallel_setup_cost = 0; set min_parallel_table_scan_size = 0;"

start() {
	find_pg
	find_goopg
	say "a PostgreSQL server (port $PG_PORT) and a goopg coordinator (port $COORD_PORT) on this machine"
	if ! pg_isready -q -h 127.0.0.1 -p "$PG_PORT"; then
		if [ ! -d "$WORK/local" ]; then
			initdb -D "$WORK/local" -U postgres -A trust --locale=C -E UTF8 >"$WORK/initdb.log"
			cat >>"$WORK/local/postgresql.conf" <<-C
				listen_addresses = '127.0.0.1'
				unix_socket_directories = ''
				port = $PG_PORT
				shared_buffers = 2GB
				max_connections = 200
				max_worker_processes = $((PARTS + 8))
				max_wal_size = 8GB
				maintenance_work_mem = 256MB
			C
		fi
		pg_ctl -D "$WORK/local" -l "$WORK/local.log" -w start >/dev/null
	fi
	[ "$(local_pg -At -c 'show data_directory')" = "$WORK/local" ] || die "port $PG_PORT belongs to another server"
	if ! pg_isready -q -h 127.0.0.1 -p "$COORD_PORT"; then
		[ -d "$WORK/coord" ] || "$GOOPG" init -D "$WORK/coord" >"$WORK/coord.log" 2>&1
		GOOPG_CG_UNIT=sharding-demo setsid "$repo/scripts/goopg-test-run.sh" "$GOOPG" start -D "$WORK/coord" --listen "127.0.0.1:$COORD_PORT" \
			>>"$WORK/coord.log" 2>&1 </dev/null &
		for _ in $(seq 100); do
			pg_isready -q -h 127.0.0.1 -p "$COORD_PORT" && break
			sleep 0.2
		done
	fi
	[ "$(sed -n 4p "$WORK/coord/postmaster.pid" 2>/dev/null)" = "$COORD_PORT" ] && coord -c "select 1" -o /dev/null || die "port $COORD_PORT belongs to another server, or see $WORK/coord.log"
	echo "this machine:      $(local_pg -At -c 'select version()')"
	echo "the other machine: $(remote_admin -At -c 'select version()')"
	echo "coordinator:       goopg $(git -C "$repo" rev-parse --short HEAD 2>/dev/null)"
	[ "$(local_pg -At -c 'show debug_assertions')" = off ] || echo "WARNING: the local PostgreSQL has assertions and is slower than a normal one"
}

from_source() { # from_source TABLE CONDITION
	local cols
	cols=$(names "${!1}")
	PGPASSWORD=$SOURCE_PASSWORD PGOPTIONS='-c default_transaction_read_only=on' sql -h "$shost" -p "$sport" -U "$SOURCE_USER" -d "$sdb" \
		-c "copy (select $cols from $1 where $2) to stdout" | local_pg -c "copy $1 ($cols) from stdin"
}
finish_partition() {
	echo "alter table orders_$1 add primary key (o_orderkey);"
	echo "alter table lineitem_$1 add primary key (l_orderkey, l_linenumber);"
	echo "create view order_qty_$1 as select l_orderkey, sum(l_quantity) as qty from lineitem_$1 group by l_orderkey;"
	echo "vacuum analyze orders_$1;"
	echo "vacuum analyze lineitem_$1;"
}
load() { # everything on the local server; its partitions are also the tables that the coordinator reads
	find_pg
	say "loading orders, lineitem and customer into the local PostgreSQL, $PARTS partitions"
	local r k step=$((MAXKEY / 4 + 1)) pids=()
	{
		echo "drop table if exists orders, lineitem, customer cascade;"
		echo "create table orders ($orders) partition by hash (o_orderkey);"
		echo "create table lineitem ($lineitem) partition by hash (l_orderkey);"
		echo "create table customer ($customer);"
		for ((r = 0; r < PARTS; r++)); do
			echo "create table orders_$r partition of orders for values with (modulus $PARTS, remainder $r);"
			echo "create table lineitem_$r partition of lineitem for values with (modulus $PARTS, remainder $r);"
		done
	} | PGOPTIONS='-c client_min_messages=warning' local_pg -f -
	from_source customer true &
	pids+=($!)
	from_source orders "o_orderkey <= $MAXKEY" &
	pids+=($!)
	for k in 0 1 2 3; do
		from_source lineitem "l_orderkey > $((k * step)) and l_orderkey <= least($(((k + 1) * step)), $MAXKEY)" &
		pids+=($!)
	done
	wait_all "${pids[@]}"
	pids=()
	for ((r = 0; r < PARTS; r++)); do
		finish_partition "$r" | local_pg -f - &
		pids+=($!)
	done
	wait_all "${pids[@]}"
	local_pg -c "alter table customer add primary key (c_custkey)" \
		-c "create view order_qty as select l_orderkey, sum(l_quantity) as qty from lineitem group by l_orderkey" -c "vacuum analyze customer" -c "analyze orders" -c "analyze lineitem"
	local_pg -c "select (select count(*) from orders) as orders, (select count(*) from lineitem) as lineitem, (select count(*) from customer) as customer"
}

remote_database() { # an empty one, if it is not from this load
	local stamp comment
	stamp=$(local_pg -At -c "select 'demo_q18.sh ' || md5(string_agg(oid::text, ',' order by oid)) from pg_class where relname ~ '^(orders|lineitem)_[0-9]+\$'")
	comment=$(remote_admin -At -c "select coalesce(shobj_description(oid, 'pg_database'), 'none') from pg_database where datname = '$REMOTE_DB'")
	[ "$comment" != "$stamp" ] || return 0
	case $comment in
	'') ;;
	'demo_q18.sh '*) remote_admin -c "drop database $REMOTE_DB" ;;
	*) die "$REMOTE has a database $REMOTE_DB that this script did not make: choose another REMOTE_DB" ;;
	esac
	remote_admin -c "create database $REMOTE_DB template template0 encoding 'UTF8' locale 'C'" -c "comment on database $REMOTE_DB is '$stamp'"
}
to_remote() { # to_remote PARTITION, if it is not there yet
	local t
	[ "$(remote_pg -At -c "select to_regclass('order_qty_$1') is null")" = t ] || return 0
	PGOPTIONS='-c client_min_messages=warning' remote_pg -c "drop table if exists orders_$1, lineitem_$1" \
		-c "create table orders_$1 ($orders)" -c "create table lineitem_$1 ($lineitem)"
	for t in orders lineitem; do local_pg -c "copy ${t}_$1 to stdout" | remote_pg -c "copy ${t}_$1 from stdin"; done
	finish_partition "$1" | remote_pg -f -
}

require_loaded() { # the repl steps build on start and load; they do not repeat them
	# load is done only when its last steps ran: the primary key of customer, the order_qty view and
	# analyzed row counts; a load that stopped half way leaves tables that look ready and are not
	pg_isready -q -h 127.0.0.1 -p "$PG_PORT" && pg_isready -q -h 127.0.0.1 -p "$COORD_PORT" &&
		[ "$(local_pg -At -c "select to_regclass('customer') is not null and to_regclass('orders_$last') is not null
			and to_regclass('order_qty') is not null
			and exists (select 1 from pg_index where indrelid = to_regclass('customer') and indisprimary)
			and coalesce((select reltuples > 0 from pg_class where oid = to_regclass('orders')), false)
			and coalesce((select reltuples > 0 from pg_class where oid = to_regclass('customer')), false)" 2>/dev/null)" = t ] ||
		die "the local servers and their data are missing or load did not finish: run demo_q18.sh start and demo_q18.sh load first"
}
require_repl_schemas() { # plans_repl and run_repl read what setup_repl made, all four schemas of it
	local got want="4|$PARTS|$PARTS|$PARTS|$PARTS|$PARTS|$PARTS"
	got=$(coord -At -F'|' -c "select
		(select count(*) from pg_namespace where nspname in ('one_machine', 'two_machines', 'one_machine_repl', 'two_machines_repl')),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'one_machine' and p.relname = 'orders'),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'one_machine' and p.relname = 'order_qty'),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'two_machines' and p.relname = 'orders'),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'two_machines' and p.relname = 'order_qty'),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'one_machine_repl' and p.relname = 'q18_parts'),
		(select count(*) from pg_inherits i join pg_class p on p.oid = i.inhparent join pg_namespace s on s.oid = p.relnamespace where s.nspname = 'two_machines_repl' and p.relname = 'q18_parts')" 2>/dev/null) || got=
	[ "$got" = "$want" ] ||
		die "the coordinator does not have the four schemas with $PARTS partitions each (schemas|partitions: ${got:-none}): run demo_q18.sh setup_repl first"
}
customer_to_remote() { # the whole customer table on the other machine too, if it is not the same there yet
	local here there
	here=$(local_pg -At -F'|' -c "select count(*), coalesce(sum(c_custkey), 0) from customer")
	there=$(remote_pg -At -F'|' -c "select count(*), coalesce(sum(c_custkey), 0) from customer" 2>/dev/null) || there=
	if [ "$there" = "$here" ]; then
		# the same rows are not enough: without the primary key the join of a partition is another plan
		[ "$(remote_pg -At -c "select exists (select 1 from pg_index where indrelid = to_regclass('customer') and indisprimary)")" = t ] ||
			remote_pg -c "alter table customer add primary key (c_custkey)" -c "vacuum analyze customer"
		return 0
	fi
	# cascade also takes the q18 views that read customer; they are made again after this
	PGOPTIONS='-c client_min_messages=warning' remote_pg -c "drop table if exists customer cascade" -c "create table customer ($customer)"
	local_pg -c "copy customer to stdout" | remote_pg -c "copy customer from stdin"
	remote_pg -c "alter table customer add primary key (c_custkey)" -c "vacuum analyze customer"
}
q18_view() { # q18_view PARTITION: the whole of Q18 for one partition, where its rows and customer are
	echo "create or replace view q18_$1 as
select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty
from orders_$1 join order_qty_$1 on o_orderkey = l_orderkey and qty > 300
join customer on c_custkey = o_custkey;"
}
q18_views_here() {
	local r
	for ((r = 0; r < PARTS; r++)); do q18_view "$r"; done | local_pg -f -
}

# What postgres_fdw sends for one partition, by as many clients at a time as the machine gets partitions. The query
# is ready when the slower machine is. The coordinator opens the transactions on its
# connections one after the other, so each partition on the other machine costs a round trip on top.
milliseconds() { # milliseconds CLIENTS TRANSACTIONS SCRIPT connection...: the best of 3 rounds, for other work disturbs
	local n=$1 t=$2 script=$WORK/$3
	shift 3
	for _ in 1 2 3; do pgbench -n -c "$n" -j "$n" -t "$t" -f "$script" "$@" 2>"$WORK/pgbench.err" || break; done |
		awk '/latency average/ { if (!n++ || $4 < best) best = $4 } END { print best; exit n < 3 }' || die "pgbench failed: $(cat "$WORK/pgbench.err")"
}
calibrate() {
	find_pg
	say "measuring both machines with one partition (1/$PARTS of the rows)"
	remote_database
	to_remote "$last"
	cat >"$WORK/partition.sql" <<-Q
		begin;
		declare c cursor for select o_custkey, o_orderkey, o_orderdate, o_totalprice, qty from orders_$last join order_qty_$last on o_orderkey = l_orderkey where qty > 300;
		fetch 1000 from c;
		close c;
		commit;
	Q
	calibrate_loop partition.sql remote_parts
}
calibrate_repl() {
	find_pg
	require_loaded
	say "measuring both machines with one partition of the repl query (1/$PARTS of the rows, customer on both)"
	remote_database
	to_remote "$last"
	customer_to_remote
	q18_views_here
	q18_view "$last" | remote_pg -f -
	cat >"$WORK/partition_repl.sql" <<-Q
		begin;
		declare c cursor for select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from q18_$last;
		fetch 1000 from c;
		close c;
		commit;
	Q
	calibrate_loop partition_repl.sql remote_parts_repl
}
calibrate_loop() { # calibrate_loop SCRIPT CHOSEN-FILE: the split with the smallest time of the slower machine
	echo "select 1;" >"$WORK/trip.sql"
	local w here_ms there_ms ms trip best=0 best_ms='' slower=0
	local l=(-h 127.0.0.1 -p "$PG_PORT" -U postgres postgres) o=(-h "$rhost" -p "$rport" -U "$REMOTE_USER" "$REMOTE_DB")
	milliseconds 1 4 "$1" "${l[@]}" >/dev/null # into the cache
	milliseconds 1 4 "$1" "${o[@]}" >/dev/null
	trip=$(milliseconds 1 100 trip.sql "${o[@]}")
	echo "a round trip to the other machine takes $trip ms"
	printf '%24s | %10s | %22s | %s\n' "partitions here + there" "here (ms)" "there + trips (ms)" "the slower one (ms)"
	for ((w = 0; w <= last && slower < 2; w++)); do
		here_ms=$(milliseconds $((PARTS - w)) 3 "$1" "${l[@]}") there_ms=0
		[ "$w" = 0 ] || there_ms=$(milliseconds "$w" 3 "$1" "${o[@]}")
		ms=$(awk -v a="$here_ms" -v b="$there_ms" -v t="$trip" -v w="$w" 'BEGIN { b += w * t; print (a > b ? a : b) }')
		printf '%19d + %2d | %10.1f | %10.1f + %9s | %.1f\n' $((PARTS - w)) "$w" "$here_ms" "$there_ms" \
			"$(awk -v t="$trip" -v w="$w" 'BEGIN { printf "%.1f", w * t }')" "$ms"
		if [ -z "$best_ms" ] || awk -v a="$ms" -v b="$best_ms" 'BEGIN { exit !(a < b) }'; then best=$w best_ms=$ms; fi
		# from here on the other machine decides, and more partitions make it only slower
		if awk -v a="$ms" -v b="$here_ms" 'BEGIN { exit !(a > b) }'; then slower=$((slower + 1)); fi
	done
	echo "$best" >"$WORK/$2"
	echo "chosen: $((PARTS - best)) partitions here, $best on the other machine"
}
remote_parts() {
	local n=${REMOTE_PARTS:-}
	[ -n "$n" ] || n=$(cat "$WORK/remote_parts" 2>/dev/null) || die "calibrate first, or set REMOTE_PARTS"
	[[ $n =~ ^[0-9]+$ ]] && [ "$n" -ge 1 ] && [ "$n" -lt "$PARTS" ] || die "$n of $PARTS partitions on the other machine: nothing to compare"
	echo "$n"
}

remote_parts_repl() {
	local n=${REMOTE_PARTS_REPL:-}
	[ -n "$n" ] || n=$(cat "$WORK/remote_parts_repl" 2>/dev/null) || die "calibrate_repl first, or set REMOTE_PARTS_REPL"
	[[ $n =~ ^[0-9]+$ ]] && [ "$n" -ge 1 ] && [ "$n" -lt "$PARTS" ] || die "$n of $PARTS partitions on the other machine: nothing to compare"
	echo "$n"
}

coordinator_servers() { # a server is one connection, and that runs one query at a time: each partition has its own
	# Planning with use_remote_estimate would cost some round trips per partition. Without it the planner does not know
	# that a row fetched is dearer than one joined on the shard, unless fdw_tuple_cost says so.
	local r options="async_capable 'true', parallel_commit 'true', fdw_tuple_cost '10'"
	for ((r = 0; r < PARTS; r++)); do
		echo "drop server if exists here_$r, there_$r cascade;"
		echo "create server here_$r foreign data wrapper postgres_fdw options (host '127.0.0.1', port '$PG_PORT', dbname 'postgres', $options);"
		echo "create user mapping for current_user server here_$r options (user 'postgres');"
		echo "create server there_$r foreign data wrapper postgres_fdw options (host $(literal "$rhost"), port '$rport', dbname '$REMOTE_DB', $options);"
		echo "create user mapping for current_user server there_$r options (user $(literal "$REMOTE_USER"));"
	done
}
coordinator_schema() { # coordinator_schema SCHEMA PARTITIONS-OF-THE-OTHER-MACHINE: orders, lineitem, order_qty, customer here
	local r t at
	echo "create schema $1; set search_path = $1;"
	echo "create table orders ($orders) partition by hash (o_orderkey);"
	echo "create table lineitem ($lineitem) partition by hash (l_orderkey);"
	echo "create table order_qty (l_orderkey numeric not null, qty numeric) partition by hash (l_orderkey);" # over the views
	echo "create foreign table customer ($customer) server here_0 options (schema_name 'public');"
	for ((r = 0; r < PARTS; r++)); do
		at=here
		[ "$1" = one_machine ] || [ "$r" -lt $((PARTS - $2)) ] || at=there
		for t in orders lineitem order_qty; do
			echo "create foreign table ${t}_${r}_$at partition of $t for values with (modulus $PARTS, remainder $r) server ${at}_$r options (schema_name 'public', table_name '${t}_$r');"
		done
	done
}
coordinator_schema_repl() { # coordinator_schema_repl SCHEMA PARTITIONS-OF-THE-OTHER-MACHINE: only q18_parts, over the q18 views
	local r at
	echo "create schema $1; set search_path = $1;"
	echo "create table q18_parts (c_name varchar(25), c_custkey numeric, o_orderkey numeric, o_orderdate timestamp, o_totalprice numeric, qty numeric) partition by hash (o_orderkey);"
	for ((r = 0; r < PARTS; r++)); do
		at=here
		[ "$1" = one_machine_repl ] || [ "$r" -lt $((PARTS - $2)) ] || at=there
		echo "create foreign table q18_parts_${r}_$at partition of q18_parts for values with (modulus $PARTS, remainder $r) server ${at}_$r options (schema_name 'public', table_name 'q18_$r');"
	done
}
coordinator_tables() { # coordinator_tables PARTITIONS-OF-THE-OTHER-MACHINE
	echo "create extension if not exists postgres_fdw; drop schema if exists one_machine, two_machines cascade;"
	coordinator_servers
	coordinator_schema one_machine "$1"
	coordinator_schema two_machines "$1"
}
setup() {
	find_pg
	local n r pids=()
	n=$(remote_parts)
	say "copying $n of $PARTS partitions to $REMOTE; the tables of the coordinator"
	remote_database
	for ((r = PARTS - n; r < PARTS; r++)); do
		to_remote "$r" &
		pids+=($!)
		[ ${#pids[@]} -lt 4 ] || { wait_all "${pids[@]}"; pids=(); }
	done
	[ ${#pids[@]} = 0 ] || wait_all "${pids[@]}"
	coordinator_tables "$n" | PGOPTIONS='-c client_min_messages=warning' coord -f -
	pids=()
	for r in one_machine.orders one_machine.order_qty one_machine.customer two_machines.orders two_machines.order_qty two_machines.customer; do
		coord -c "analyze $r" &
		pids+=($!)
	done
	wait_all "${pids[@]}"
	echo "schema one_machine:  $PARTS partitions on this machine"
	echo "schema two_machines: $((PARTS - n)) partitions on this machine, $n on $rhost"
}

setup_repl() {
	find_pg
	require_loaded
	local n r pids=()
	n=$(remote_parts_repl)
	say "copying $n of $PARTS partitions and customer to $REMOTE; the tables of the coordinator, old and repl"
	remote_database
	for ((r = PARTS - n; r < PARTS; r++)); do
		to_remote "$r" &
		pids+=($!)
		[ ${#pids[@]} -lt 4 ] || { wait_all "${pids[@]}"; pids=(); }
	done
	[ ${#pids[@]} = 0 ] || wait_all "${pids[@]}"
	customer_to_remote
	q18_views_here
	for ((r = PARTS - n; r < PARTS; r++)); do q18_view "$r"; done | remote_pg -f -
	# two_machines is rebuilt at the split calibrate_repl chose, so that old and repl differ only in
	# where customer is and what the coordinator is asked; one_machine does not depend on the split
	{
		echo "create extension if not exists postgres_fdw; drop schema if exists one_machine, two_machines, one_machine_repl, two_machines_repl cascade;"
		coordinator_servers
		coordinator_schema one_machine "$n"
		coordinator_schema two_machines "$n"
		coordinator_schema_repl one_machine_repl "$n"
		coordinator_schema_repl two_machines_repl "$n"
	} | PGOPTIONS='-c client_min_messages=warning' coord -f -
	pids=()
	for r in one_machine.orders one_machine.order_qty one_machine.customer two_machines.orders two_machines.order_qty two_machines.customer \
		one_machine_repl.q18_parts two_machines_repl.q18_parts; do
		coord -c "analyze $r" &
		pids+=($!)
	done
	wait_all "${pids[@]}"
	echo "schema one_machine:       $PARTS partitions here, customer here"
	echo "schema two_machines:      $((PARTS - n)) partitions here, $n on $rhost, customer here"
	echo "schema one_machine_repl:  $PARTS partitions here, the view form on one machine"
	echo "schema two_machines_repl: $((PARTS - n)) partitions here, $n on $rhost, customer on both machines"
}

plans() {
	find_pg
	local n s q
	n=$(remote_parts)
	say "Q18 as in the specification"
	echo "$q18"
	say "Q18 as the coordinator gets it"
	echo "$q18_shards"
	say "PostgreSQL on this machine alone, Q18 as in the specification"
	local_pg -At -c "$settings_alone" -c "explain (analyze, costs off, buffers off) $q18"
	say "PostgreSQL on this machine alone, the query of the coordinator"
	local_pg -At -c "$settings_alone" -c "explain (analyze, costs off, buffers off) $q18_shards"
	for s in one_machine two_machines; do
		say "coordinator, $s (_here: on this machine, _there: on the other one; without the lines \"Output\")"
		# the first run makes the connections and is not shown
		coord -At -c "set search_path = $s" -c "$settings" -o /dev/null -c "$q18_shards" -c "\\o" -c "explain (analyze, verbose, costs off) $q18_shards" |
			sed '/^ *Output: /d'
	done
	q="select o_custkey, o_orderkey, o_orderdate, o_totalprice, qty from orders_@ join order_qty_@ on o_orderkey = l_orderkey where qty > 300"
	say "PostgreSQL on this machine for one partition"
	local_pg -At -c "begin" -c "explain declare c cursor for ${q//@/0}"
	say "PostgreSQL on the other machine for one partition"
	remote_pg -At -c "begin" -c "explain declare c cursor for ${q//@/$last}"
}

plans_repl() {
	find_pg
	require_loaded
	require_repl_schemas
	local n s out
	n=$(remote_parts_repl)
	say "Q18 with customer on both machines, as the coordinator gets it"
	echo "$q18_repl"
	for s in one_machine_repl two_machines_repl; do
		say "coordinator, $s (_here: on this machine, _there: on the other one; without the lines \"Output\")"
		# the first run makes the connections and is not shown
		out=$(coord -At -c "set search_path = $s" -c "$settings" -o /dev/null -c "$q18_repl" -c "\o" -c "explain (analyze, verbose, costs off) $q18_repl" |
			sed '/^ *Output: /d')
		printf '%s\n' "$out"
		printf 'Async Foreign Scan nodes: %s of %s partitions\n' "$(printf '%s\n' "$out" | awk '/Async Foreign Scan/ { n++ } END { print n + 0 }')" "$PARTS"
	done
	say "PostgreSQL on this machine for one partition, the view q18_0"
	local_pg -At -c "begin" -c "explain declare c cursor for select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from q18_0"
	say "PostgreSQL on the other machine for one partition, the view q18_$last"
	remote_pg -At -c "begin" -c "explain declare c cursor for select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from q18_$last"
	echo "the split is $((PARTS - n)) partitions here, $n on $rhost"
}

summary() { # summary TITLE < milliseconds: a line for the table, and the median into fd 3
	sort -n | awk -v t="$1" '{ a[NR] = $1 } END { m = a[int((NR + 1) / 2)]; printf "%-62s %8.0f %8.0f %8.0f\n", t, m, a[1], a[NR]; print m > "/dev/fd/3" }'
}
every_second() { awk -v r="$1" '/^Time:/ && ++n > 2 && (n + 1) % 2 == r { print $2 }' "$2"; } # without the first pair
run() {
	find_pg
	local n i s
	n=$(remote_parts)
	say "Q18, $RUNS runs of each configuration in turns, after one that is not counted"
	{
		echo "$settings"
		for ((i = 0; i <= RUNS; i++)); do
			for s in one_machine two_machines; do
				printf 'set search_path = %s;\n\\o %s\n\\timing on\n%s;\n\\timing off\n\\o\n' "$s" "$WORK/$s.rows" "$q18_shards"
			done
		done
	} | coord -A -f - >"$WORK/shards.times"
	{
		echo "$settings_alone"
		for ((i = 0; i <= RUNS; i++)); do
			printf '\\o %s\n\\timing on\n%s;\n\\timing off\n\\o\n' "$WORK/plain.rows" "$q18" "$WORK/same.rows" "$q18_shards"
		done
	} | local_pg -A -f - >"$WORK/plain.times"
	for s in same one_machine two_machines; do
		cmp -s "$WORK/plain.rows" "$WORK/$s.rows" || die "$s gives other rows than PostgreSQL alone: diff $WORK/plain.rows $WORK/$s.rows"
	done
	head -6 "$WORK/two_machines.rows"
	echo "... $(tail -1 "$WORK/two_machines.rows"), the same rows from all configurations"
	{
		printf '\n%-62s %8s %8s %8s\n' milliseconds median min max
		every_second 0 "$WORK/plain.times" | summary "PostgreSQL here alone, parallel, Q18 as in the specification"
		every_second 1 "$WORK/plain.times" | summary "PostgreSQL here alone, parallel, the query of the coordinator"
		every_second 0 "$WORK/shards.times" | summary "one machine:  coordinator, $PARTS partitions here"
		every_second 1 "$WORK/shards.times" | summary "two machines: coordinator, $((PARTS - n)) partitions here, $n on the other"
	} 3>"$WORK/medians"
	awk '{ a[NR] = $1 } END {
		alone = a[1] < a[2] ? a[1] : a[2]
		printf "\ntwo machines are %.2f times as fast as one behind the coordinator, and %.2f times as fast as PostgreSQL alone\n", a[3] / a[4], alone / a[4]
		exit !(a[4] < a[3] && a[4] < alone) }' "$WORK/medians" ||
		die "the other machine did not make the query faster this time; is one of them busy? $(uptime)"
}

config_times() { # config_times CONFIG TIMES: the times of one of the four, without the first round
	# run_repl turns the order of the four by one each round, so a time belongs to the configuration
	# (position + round) mod 4 of its round; the first round makes the connections and is not counted
	awk -v c="$1" '/^Time:/ { n++; round = int((n - 1) / 4); pos = (n - 1) % 4
		if (round >= 1 && (pos + round % 4) % 4 == c) print $2 }' "$2"
}
run_repl() {
	find_pg
	require_loaded
	require_repl_schemas
	local n i k c s async
	local schemas=(one_machine two_machines one_machine_repl two_machines_repl)
	local queries=("$q18_shards" "$q18_shards" "$q18_repl" "$q18_repl")
	n=$(remote_parts_repl)
	# the repl form is only the comparison it claims to be if every partition is fetched asynchronously;
	# a plan that fetches them one after the other would be timed as if it were the view form
	async=$(coord -At -c "set search_path = two_machines_repl" -c "$settings" -c "explain $q18_repl" |
		awk '/Async Foreign Scan/ { n++ } END { print n + 0 }')
	[ "$async" -ge "$PARTS" ] ||
		die "two_machines_repl has $async Async Foreign Scan nodes for $PARTS partitions: the partitions would not be fetched at the same time, so the times would not compare what they claim; see plans_repl"
	say "Q18, $RUNS runs of each of the four configurations in turns, after one round that is not counted"
	mkdir -p "$WORK/repl-rows"
	{
		echo "$settings"
		for ((i = 0; i <= RUNS; i++)); do
			for ((k = 0; k < 4; k++)); do
				c=$(((k + i) % 4))
				printf 'set search_path = %s;\n\\o %s\n\\timing on\n%s;\n\\timing off\n\\o\n' \
					"${schemas[$c]}" "$WORK/repl-rows/${schemas[$c]}.$i.rows" "${queries[$c]}"
			done
		done
	} | coord -A -f - >"$WORK/repl.times"
	{
		echo "$settings_alone"
		for ((i = 0; i <= RUNS; i++)); do
			printf '\\o %s\n\\timing on\n%s;\n\\timing off\n\\o\n' "$WORK/repl-rows/plain.$i.rows" "$q18"
		done
	} | local_pg -A -f - >"$WORK/plain-repl.times"
	for s in "${schemas[@]}"; do
		for ((i = 0; i <= RUNS; i++)); do
			cmp -s "$WORK/repl-rows/plain.$i.rows" "$WORK/repl-rows/$s.$i.rows" ||
				die "$s gives other rows than PostgreSQL alone in round $i: diff $WORK/repl-rows/plain.$i.rows $WORK/repl-rows/$s.$i.rows"
		done
	done
	head -6 "$WORK/repl-rows/two_machines_repl.$RUNS.rows"
	echo "... $(tail -1 "$WORK/repl-rows/two_machines_repl.$RUNS.rows"), the same rows from all configurations, in every round"
	{
		printf '\n%-62s %8s %8s %8s\n' milliseconds median min max
		awk '/^Time:/ && ++n > 1 { print $2 }' "$WORK/plain-repl.times" |
			summary "PostgreSQL here alone, parallel, Q18 as in the specification"
		config_times 0 "$WORK/repl.times" | summary "one machine:  coordinator, $PARTS partitions here, customer here"
		config_times 1 "$WORK/repl.times" | summary "two machines: coordinator, $((PARTS - n)) here, $n there, customer here"
		config_times 2 "$WORK/repl.times" | summary "one machine:  coordinator, $PARTS partitions here, view form"
		config_times 3 "$WORK/repl.times" | summary "two machines: coordinator, $((PARTS - n)) here, $n there, customer on both"
	} 3>"$WORK/medians-repl"
	# slower is a result too, not a failure: the other machine may be busy, or customer here only may win
	awk '{ a[NR] = $1 } END {
		printf "\ntwo machines with customer on both are %.2f times as fast as two machines with customer here only,\n", a[3] / a[5]
		printf "and %.2f times as fast as one machine with the view form\n", a[4] / a[5] }' "$WORK/medians-repl"
}
repl() {
	calibrate_repl
	setup_repl
	plans_repl
	run_repl
}

stop() {
	find_pg
	if [ -f "$WORK/coord/postmaster.pid" ]; then
		find_goopg
		"$GOOPG" stop -D "$WORK/coord" >/dev/null || true
	fi
	[ ! -f "$WORK/local/postmaster.pid" ] || pg_ctl -D "$WORK/local" -m fast stop >/dev/null || true
}
drop() {
	stop
	rm -rf "$WORK/coord" "$WORK/local" "$WORK/remote_parts" "$WORK/remote_parts_repl"
	case $(remote_admin -At -c "select shobj_description(oid, 'pg_database') from pg_database where datname = '$REMOTE_DB'") in
	'demo_q18.sh '*) remote_admin -c "drop database $REMOTE_DB" ;;
	esac
	rm -f "$WORK/pgpass"
}

case $1 in
all)
	start
	load
	calibrate
	setup
	plans
	run
	;;
start | load | calibrate | setup | plans | run | repl | calibrate_repl | setup_repl | plans_repl | run_repl | stop | drop) "$1" ;;
*) usage ;;
esac
