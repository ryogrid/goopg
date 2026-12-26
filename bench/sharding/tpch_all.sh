#!/usr/bin/env bash
# All eight TPC-H tables over PostgreSQL servers with postgres_fdw, and the 22
# queries over them, compared with one server that has the same rows. See README.md.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
usage() {
	cat >&2 <<'U'
usage: tpch_all.sh one | setup | attach | check | plans | analyze | rows | drop

  one     make the tables of the scale factor on one server, with rows of SOURCE
  setup   make the tables on the shards and on the coordinator, load them from
          that server, ANALYZE
  attach  give another coordinator the shards that setup has filled
  check   run the queries on the coordinator and on the one server and compare
  plans   EXPLAIN (VERBOSE, COSTS OFF) of the queries on the coordinator
  analyze EXPLAIN (ANALYZE, VERBOSE, COSTS OFF, TIMING OFF) of them
  rows    their rows
  drop    drop the schema and the servers of setup, here and on the shards

environment (an address is host:port/database; a host can be a socket directory)
  COORD            the coordinator, goopg or PostgreSQL
  SHARDS           "address[=weight] ...": a shard gets as many partitions as its
                   weight (1)
  ONE              the one server (one, setup, check)
  SOURCE           a database with the TPC-H tables, only read (one)
  SOURCE_USER      the user of SOURCE (PGUSER)
  SF               scale factor of the tables, up to that of SOURCE (0.05)
  SOURCE_SF        scale factor of SOURCE (1)
  SCHEMA           schema of the tables, everywhere (tpch_all)
  BY               hash or range: how orders and lineitem are partitioned (hash)
  SMALL            foreign or local: supplier, nation and region are foreign tables
                   of the first shard or tables of the coordinator (foreign)
  REMOTE_ESTIMATE  use_remote_estimate of the servers (true)
  SHARD_OPTIONS    settings for the sessions on the shards, for goopg shards only, for
                   example "-c work_mem=4MB"; see README.md (none)
  PARTITIONWISE    enable_partitionwise_join and _aggregate for the queries (on)
  QUERIES          the numbers of the queries to run (1 to 22)
  PGUSER           the user everywhere (postgres)
Passwords come from ~/.pgpass or the environment, never from an argument.
U
	exit 2
}

[ $# = 1 ] || usage
SCHEMA=${SCHEMA:-tpch_all}
. "$here/common.sh"
SF=${SF:-0.05} SOURCE_SF=${SOURCE_SF:-1} BY=${BY:-hash} SMALL=${SMALL:-foreign} PARTITIONWISE=${PARTITIONWISE:-on}
QUERIES=${QUERIES:-$(seq 22)}
[[ $SF =~ ^[0-9]+(\.[0-9]+)?$ && $SOURCE_SF =~ ^[0-9]+(\.[0-9]+)?$ ]] || { echo "SF and SOURCE_SF have to be numbers" >&2; exit 2; }
[[ $BY =~ ^(hash|range)$ && $SMALL =~ ^(foreign|local)$ && $PARTITIONWISE =~ ^(on|off)$ ]] || usage
[[ $QUERIES =~ ^[0-9[:space:]]+$ ]] || usage
of() { awk -v sf="$SF" -v n="$1" 'BEGIN { printf "%d", sf * n + 0.5 }'; }
MAXORDER=$(of 6000000) MAXPART=$(of 200000) MAXSUPPLIER=$(of 10000) MAXCUSTOMER=$(($(of 50000) * 3))

part="p_partkey numeric not null, p_name varchar(55), p_mfgr char(25), p_brand char(10), p_type varchar(25), p_size numeric, p_container char(10), p_retailprice numeric, p_comment varchar(23)"
partsupp="ps_partkey numeric not null, ps_suppkey numeric not null, ps_availqty numeric, ps_supplycost numeric not null, ps_comment varchar(199)"
supplier="s_suppkey numeric not null, s_name char(25), s_address varchar(40), s_nationkey numeric, s_phone char(15), s_acctbal numeric, s_comment varchar(102)"
nation="n_nationkey numeric not null, n_name char(25), n_regionkey numeric, n_comment varchar(152)"
region="r_regionkey numeric not null, r_name char(25), r_comment varchar(152)"
partitioned=(orders lineitem part partsupp customer) small=(supplier nation region)

indexes() { # indexes SUFFIX TABLE...
	local n=$1 t
	shift
	for t; do
		case $t in
		orders) echo "alter table orders$n add primary key (o_orderkey); create index on orders$n (o_custkey);" ;;
		lineitem) echo "alter table lineitem$n add primary key (l_orderkey, l_linenumber); create index on lineitem$n (l_partkey, l_suppkey);" ;;
		part) echo "alter table part$n add primary key (p_partkey);" ;;
		partsupp) echo "alter table partsupp$n add primary key (ps_partkey, ps_suppkey); create index on partsupp$n (ps_suppkey);" ;;
		customer) echo "alter table customer$n add primary key (c_custkey); create index on customer$n (c_nationkey);" ;;
		supplier) echo "alter table supplier$n add primary key (s_suppkey); create index on supplier$n (s_nationkey);" ;;
		nation) echo "alter table nation$n add primary key (n_nationkey); create index on nation$n (n_regionkey);" ;;
		region) echo "alter table region$n add primary key (r_regionkey);" ;;
		esac
	done
}
# revenue0 is the view of Q15.
view="create view revenue0 (supplier_no, total_revenue) as select l_suppkey, sum(l_extendedprice * (1 - l_discount)) from lineitem where l_shipdate >= date '1996-01-01' and l_shipdate < date '1996-01-01' + interval '3 months' group by l_suppkey;"

shard_tables() { # the partitions of shard $1 begin at remainder $2
	echo "create schema $SCHEMA; set search_path = $SCHEMA;"
	local r t
	for ((r = $2; r < $2 + weights[$1]; r++)); do
		for t in "${partitioned[@]}"; do echo "create table ${t}_$r (${!t});"; done
	done
	if [ "$1" = 0 ] && [ $SMALL = foreign ]; then
		for t in "${small[@]}"; do echo "create table $t (${!t});"; done
	fi
}
shard_indexes() {
	echo "set search_path = $SCHEMA;"
	local r
	for ((r = $2; r < $2 + weights[$1]; r++)); do indexes "_$r" "${partitioned[@]}"; done
	[ "$1" != 0 ] || [ $SMALL = local ] || indexes "" "${small[@]}"
}

coordinator_tables() {
	echo "create extension if not exists postgres_fdw; create schema $SCHEMA; set search_path = $SCHEMA;"
	local t by i r first=0 bounds
	for t in "${partitioned[@]}"; do
		by=hash
		[[ $t != orders && $t != lineitem ]] || by=$BY
		echo "create table $t (${!t}) partition by $by ($(names "${!t}" | cut -d, -f1));"
	done
	for i in "${!addresses[@]}"; do
		shard_server "$i"
		for ((r = first; r < first + weights[i]; r++)); do
			for t in "${partitioned[@]}"; do
				bounds="with (modulus $modulus, remainder $r)"
				if [[ $BY = range && ($t = orders || $t = lineitem) ]]; then
					bounds="from ($((r == 0 ? 0 : MAXORDER * r / modulus + 1))) to ($([ $((r + 1)) = $modulus ] && echo maxvalue || echo $((MAXORDER * (r + 1) / modulus + 1))))"
				fi
				echo "create foreign table ${t}_$r partition of $t for values $bounds server ${SCHEMA}_$i;"
			done
		done
		first=$((first + weights[i]))
	done
	for t in "${small[@]}"; do
		if [ $SMALL = foreign ]; then
			echo "create foreign table $t (${!t}) server ${SCHEMA}_0;"
		else
			echo "create table $t (${!t});"
		fi
	done
	echo "$view"
}
coordinator_finish() {
	local t
	if [ $SMALL = local ]; then
		for t in "${small[@]}"; do load "$t"; done
		{ echo "set search_path = $SCHEMA;"; indexes "" "${small[@]}"; } | at "$COORD" -f -
	fi
	for t in "${partitioned[@]}" "${small[@]}"; do at "$COORD" -c "analyze $SCHEMA.$t"; done
}
load() { # load TABLE: from the one server
	local cols
	cols=$(names "${!1}")
	at "$ONE" -c "copy (select $cols from $SCHEMA.$1) to stdout" | at "$COORD" -c "copy $SCHEMA.$1 ($cols) from stdin"
}

# The rows of a smaller scale factor: the first ones of a table, with the keys of
# other tables mapped to those that are left. A part has 4 suppliers, as dbgen
# gives them; customers whose key is a multiple of 3 still have no orders.
one_rows() { # one_rows TABLE
	local cols less key="mod(@P + @I * (div($MAXSUPPLIER, 4) + div(@P - 1, $MAXSUPPLIER)), $MAXSUPPLIER) + 1"
	cols=$(names "${!1}")
	less=$(awk -v a="$SF" -v b="$SOURCE_SF" 'BEGIN { print a < b }')
	if [ "$less" = 0 ]; then
		echo "select $cols from $1"
		return
	fi
	case $1 in
	orders) echo "select ${cols/o_custkey/mod(o_custkey - 1, $MAXCUSTOMER) + 1} from orders where o_orderkey <= $MAXORDER" ;;
	lineitem)
		key=${key//@P/(mod(l_partkey - 1, $MAXPART) + 1)}
		cols=${cols/l_partkey/mod(l_partkey - 1, $MAXPART) + 1}
		echo "select ${cols/l_suppkey/${key//@I/mod(l_suppkey, 4)}} from lineitem where l_orderkey <= $MAXORDER"
		;;
	part) echo "select $cols from part where p_partkey <= $MAXPART" ;;
	partsupp)
		key=${key//@P/ps_partkey}
		echo "select ${cols/ps_suppkey/${key//@I/(row_number() over (partition by ps_partkey order by ps_suppkey) - 1)}} from partsupp where ps_partkey <= $MAXPART"
		;;
	customer) echo "select $cols from customer where c_custkey <= $MAXCUSTOMER" ;;
	supplier) echo "select $cols from supplier where s_suppkey <= $MAXSUPPLIER" ;;
	*) echo "select $cols from $1" ;;
	esac
}

queries() { # queries ADDRESS PREFIX: each into $out/N
	local n
	for n in $QUERIES; do
		sed -n "/^-- Q$n\$/,/;\$/p" "$here/all.sql" >"$out/sql"
		[ -s "$out/sql" ] || { echo "no Q$n" >&2; exit 2; }
		at "$1" -A -v fraction="$(awk -v sf="$SF" 'BEGIN { printf "%.10f", 0.0001 / sf }')" -c "set search_path = $SCHEMA" \
			-c "set enable_partitionwise_join = $PARTITIONWISE" -c "set enable_partitionwise_aggregate = $PARTITIONWISE" \
			-c "set max_parallel_workers_per_gather = 0" -f <(echo "$2" && cat "$out/sql") >"$out/$n"
	done
}
show() {
	local n
	for n in $QUERIES; do echo "=== Q$n"; cat "$out/$n"; done
}
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

case $1 in
one)
	: "${SOURCE:?see README.md}" "${ONE:?see README.md}"
	{
		echo "create schema $SCHEMA; set search_path = $SCHEMA;"
		for t in "${partitioned[@]}" "${small[@]}"; do echo "create table $t (${!t});"; done
	} | at "$ONE" -f -
	for t in "${partitioned[@]}" "${small[@]}"; do
		source_at -c "copy ($(one_rows "$t")) to stdout" | at "$ONE" -c "copy $SCHEMA.$t ($(names "${!t}")) from stdin"
	done
	{ echo "set search_path = $SCHEMA;"; indexes "" "${partitioned[@]}" "${small[@]}"; echo "$view"; } | at "$ONE" -f -
	for t in "${partitioned[@]}" "${small[@]}"; do at "$ONE" -c "vacuum analyze $SCHEMA.$t"; done
	;;
setup)
	: "${COORD:?see README.md}" "${ONE:?see README.md}"
	shards
	each_shard shard_tables
	coordinator_tables | at "$COORD" -f -
	for t in "${partitioned[@]}"; do load "$t"; done
	[ $SMALL = local ] || for t in "${small[@]}"; do load "$t"; done
	each_shard shard_indexes
	shard_vacuum
	coordinator_finish
	;;
attach)
	: "${COORD:?see README.md}"
	[ $SMALL = foreign ] || : "${ONE:?see README.md}"
	shards
	coordinator_tables | at "$COORD" -f -
	coordinator_finish
	;;
check)
	: "${COORD:?see README.md}" "${ONE:?see README.md}"
	queries "$ONE" ""
	mkdir "$out/one"
	for n in $QUERIES; do mv "$out/$n" "$out/one/"; done
	queries "$COORD" ""
	bad=0
	for n in $QUERIES; do
		if cmp -s "$out/one/$n" "$out/$n"; then
			echo "Q$n equal, $(tail -1 "$out/$n")"
		else
			echo "Q$n DIFFERS (< the one server, > the coordinator)"
			diff "$out/one/$n" "$out/$n" | head -20 || true
			bad=1
		fi
	done
	exit $bad
	;;
plans | analyze | rows)
	: "${COORD:?see README.md}"
	case $1 in
	plans) queries "$COORD" "explain (verbose, costs off)" ;;
	analyze) queries "$COORD" "explain (analyze, verbose, costs off, timing off)" ;;
	rows) queries "$COORD" "" ;;
	esac
	show
	;;
drop)
	: "${COORD:?see README.md}"
	shards
	drop_all
	;;
*) usage ;;
esac
