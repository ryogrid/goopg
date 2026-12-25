#!/usr/bin/env bash
# TPC-H orders and lineitem, hash partitioned by orderkey over PostgreSQL servers
# with postgres_fdw, and Q18, Q12 and Q4 over them, as written and in forms that
# leave more to the shards. See README.md.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
usage() {
	cat >&2 <<'U'
usage: tpch_shards.sh setup | attach | plans | rows | drop

  setup   make the tables on the shards and on the coordinator, load, ANALYZE
  attach  give another coordinator the shards that setup has filled
  plans   EXPLAIN (VERBOSE, COSTS OFF) of the queries on the coordinator
  rows    their rows
  drop    drop the schema and the servers of setup, here and on the shards

environment (an address is host:port/database; a host can be a socket directory)
  COORD            the coordinator, goopg or PostgreSQL
  SHARDS           "address[=weight] ...": a shard gets as many partitions as its
                   weight (1); the first one has customer too
  SOURCE           a database with the TPC-H tables, only read (setup)
  MAXKEY           orders up to this o_orderkey; 6000000 is scale factor 1 (300000)
  SCHEMA           schema of the tables, everywhere (tpch_shards)
  REMOTE_ESTIMATE  use_remote_estimate of the servers (true)
  SHARD_OPTIONS    settings for the sessions on the shards, the server option "options",
                   for example "-c work_mem=4MB"; for goopg shards only, see
                   README.md; setup and attach (none)
  PGUSER           the user everywhere (postgres)
  SOURCE_USER      the user of SOURCE (PGUSER)
Passwords come from ~/.pgpass or the environment, never from an argument.
U
	exit 2
}

[ $# = 1 ] || usage
: "${COORD:?see README.md}"
export PGUSER=${PGUSER:-postgres}
SCHEMA=${SCHEMA:-tpch_shards} MAXKEY=${MAXKEY:-300000} REMOTE_ESTIMATE=${REMOTE_ESTIMATE:-true} SHARD_OPTIONS=${SHARD_OPTIONS:-}
[[ $SCHEMA =~ ^[a-z_][a-z0-9_]*$ ]] || { echo "SCHEMA has to be a plain lower case name" >&2; exit 2; }
[[ $MAXKEY =~ ^[0-9]+$ ]] || { echo "MAXKEY has to be a number" >&2; exit 2; }
[[ $REMOTE_ESTIMATE =~ ^(true|false)$ ]] || { echo "REMOTE_ESTIMATE has to be true or false" >&2; exit 2; }

# split sets host, port and db from an address.
split() {
	[[ $1 =~ ^(.+):([0-9]+)/([^/=]+)$ ]] || { echo "not host:port/database: $1" >&2; exit 2; }
	host=${BASH_REMATCH[1]} port=${BASH_REMATCH[2]} db=${BASH_REMATCH[3]}
}
at() { # at ADDRESS psql-arguments...
	local host port db
	split "$1"; shift
	psql -X -q -v ON_ERROR_STOP=1 -h "$host" -p "$port" -d "$db" "$@"
}
literal() { printf "'%s'" "${1//\'/\'\'}"; }

addresses=() weights=() modulus=0
shards() {
	: "${SHARDS:?see README.md}"
	local s w
	for s in $SHARDS; do
		w=1
		[[ $s == *=* ]] && w=${s##*=} s=${s%=*}
		[[ $w =~ ^[1-9][0-9]*$ ]] || { echo "not a weight: $w" >&2; exit 2; }
		(split "$s")
		addresses+=("$s") weights+=("$w") modulus=$((modulus + w))
	done
}

orders="o_orderkey numeric not null, o_custkey numeric not null, o_orderstatus char(1), o_totalprice numeric, o_orderdate timestamp, o_orderpriority char(15), o_clerk char(15), o_shippriority numeric, o_comment varchar(79)"
lineitem="l_orderkey numeric not null, l_partkey numeric not null, l_suppkey numeric not null, l_linenumber numeric not null, l_quantity numeric not null, l_extendedprice numeric not null, l_discount numeric not null, l_tax numeric not null, l_returnflag char(1), l_linestatus char(1), l_shipdate timestamp, l_commitdate timestamp, l_receiptdate timestamp, l_shipinstruct char(25), l_shipmode char(10), l_comment varchar(44)"
customer="c_custkey numeric not null, c_name varchar(25), c_address varchar(40), c_nationkey numeric, c_phone char(15), c_acctbal numeric, c_mktsegment char(10), c_comment varchar(118)"
names() { sed -E 's/^([a-z_]+) [^,]*/\1/; s/, ([a-z_]+) [^,]*/, \1/g' <<<"$1"; }

shard_tables() { # the partitions of shard $1 begin at remainder $2
	echo "create schema $SCHEMA; set search_path = $SCHEMA;"
	local r
	for ((r = $2; r < $2 + weights[$1]; r++)); do
		echo "create table orders_$r ($orders); create table lineitem_$r ($lineitem);"
	done
	[ "$1" != 0 ] || echo "create table customer ($customer);"
}
shard_indexes() {
	echo "set search_path = $SCHEMA;"
	local r
	for ((r = $2; r < $2 + weights[$1]; r++)); do
		echo "alter table orders_$r add primary key (o_orderkey); create index on orders_$r (o_custkey);"
		echo "alter table lineitem_$r add primary key (l_orderkey, l_linenumber);"
		echo "create view order_qty_$r as select l_orderkey, sum(l_quantity) as qty from lineitem_$r group by l_orderkey;"
	done
	[ "$1" != 0 ] || echo "alter table customer add primary key (c_custkey);"
}
each_shard() { # each_shard GENERATOR: run what it writes on every shard
	local i first=0
	for i in "${!addresses[@]}"; do
		"$1" "$i" "$first" | at "${addresses[$i]}" -f -
		first=$((first + weights[i]))
	done
}

coordinator_tables() {
	echo "create extension if not exists postgres_fdw; create schema $SCHEMA; set search_path = $SCHEMA;"
	echo "create table orders ($orders) partition by hash (o_orderkey);"
	echo "create table lineitem ($lineitem) partition by hash (l_orderkey);"
	echo "create table order_qty (l_orderkey numeric not null, qty numeric) partition by hash (l_orderkey);" # over the views
	local i r first=0 host port db server extra=
	[ -z "$SHARD_OPTIONS" ] || extra=", options $(literal "$SHARD_OPTIONS")"
	for i in "${!addresses[@]}"; do
		split "${addresses[$i]}"
		server=${SCHEMA}_$i
		echo "create server $server foreign data wrapper postgres_fdw options (host $(literal "$host"), port '$port', dbname $(literal "$db"), async_capable 'true', use_remote_estimate '$REMOTE_ESTIMATE', fetch_size '1000', batch_size '1000'$extra);"
		echo "create user mapping for current_user server $server options (user $(literal "$PGUSER"));"
		for ((r = first; r < first + weights[i]; r++)); do
			echo "create foreign table orders_$r partition of orders for values with (modulus $modulus, remainder $r) server $server;"
			echo "create foreign table lineitem_$r partition of lineitem for values with (modulus $modulus, remainder $r) server $server;"
			echo "create foreign table order_qty_$r partition of order_qty for values with (modulus $modulus, remainder $r) server $server;"
		done
		first=$((first + weights[i]))
	done
	echo "create foreign table customer ($customer) server ${SCHEMA}_0;"
}
coordinator_analyze() {
	at "$COORD" -c "analyze $SCHEMA.orders" -c "analyze $SCHEMA.lineitem" -c "analyze $SCHEMA.customer" -c "analyze $SCHEMA.order_qty"
}

load() { # load TABLE COLUMNS CONDITION
	local cols
	cols=$(names "$2")
	PGUSER=${SOURCE_USER:-$PGUSER} PGOPTIONS='-c default_transaction_read_only=on' \
		at "$SOURCE" -c "copy (select $cols from $1 where $3) to stdout" |
		at "$COORD" -c "copy $SCHEMA.$1 ($cols) from stdin"
}

queries() { # queries PREFIX
	at "$COORD" -v run="$1" -c "set search_path = $SCHEMA" \
		-c "set enable_partitionwise_join = on" -c "set enable_partitionwise_aggregate = on" \
		-c "set max_parallel_workers_per_gather = 0" -f "$here/queries.sql"
}

case $1 in
setup)
	: "${SOURCE:?see README.md}"
	shards
	each_shard shard_tables
	coordinator_tables | at "$COORD" -f -
	load customer "$customer" "c_custkey in (select o_custkey from orders where o_orderkey <= $MAXKEY)"
	load orders "$orders" "o_orderkey <= $MAXKEY"
	load lineitem "$lineitem" "l_orderkey <= $MAXKEY"
	each_shard shard_indexes
	for i in "${!addresses[@]}"; do
		at "${addresses[$i]}" -At -c "select oid::regclass from pg_class where relnamespace = '$SCHEMA'::regnamespace and relkind = 'r'" |
			while read -r t; do at "${addresses[$i]}" -c "vacuum analyze $t" </dev/null; done
	done
	coordinator_analyze
	;;
attach)
	shards
	coordinator_tables | at "$COORD" -f -
	coordinator_analyze
	;;
plans) queries "explain (verbose, costs off)" ;;
rows) queries "" ;;
drop)
	shards
	{
		echo "drop schema if exists $SCHEMA cascade;"
		for i in "${!addresses[@]}"; do echo "drop server if exists ${SCHEMA}_$i cascade;"; done
	} | at "$COORD" -f -
	for s in "${addresses[@]}"; do at "$s" -c "drop schema if exists $SCHEMA cascade"; done
	;;
*) usage ;;
esac
