# Functions and tables that tpch_shards.sh and tpch_all.sh have in common.

export PGUSER=${PGUSER:-postgres}
SCHEMA=${SCHEMA:-tpch_shards} REMOTE_ESTIMATE=${REMOTE_ESTIMATE:-true} SHARD_OPTIONS=${SHARD_OPTIONS:-}
[[ $SCHEMA =~ ^[a-z_][a-z0-9_]*$ ]] || { echo "SCHEMA has to be a plain lower case name" >&2; exit 2; }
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

each_shard() { # each_shard GENERATOR: run what it writes on every shard
	local i first=0
	for i in "${!addresses[@]}"; do
		"$1" "$i" "$first" | at "${addresses[$i]}" -f -
		first=$((first + weights[i]))
	done
}

shard_vacuum() {
	local s t
	for s in "${addresses[@]}"; do
		at "$s" -At -c "select oid::regclass from pg_class where relnamespace = '$SCHEMA'::regnamespace and relkind = 'r'" |
			while read -r t; do at "$s" -c "vacuum analyze $t" </dev/null; done
	done
}
shard_server() { # the server and the user mapping for shard $1
	local host port db extra=
	split "${addresses[$1]}"
	[ -z "$SHARD_OPTIONS" ] || extra=", options $(literal "$SHARD_OPTIONS")"
	echo "create server ${SCHEMA}_$1 foreign data wrapper postgres_fdw options (host $(literal "$host"), port '$port', dbname $(literal "$db"), async_capable 'true', use_remote_estimate '$REMOTE_ESTIMATE', fetch_size '1000', batch_size '1000'$extra);"
	echo "create user mapping for current_user server ${SCHEMA}_$1 options (user $(literal "$PGUSER"));"
}
source_at() { # psql on SOURCE, which is only read
	PGUSER=${SOURCE_USER:-$PGUSER} PGOPTIONS='-c default_transaction_read_only=on' at "$SOURCE" "$@"
}
drop_all() {
	{
		echo "drop schema if exists $SCHEMA cascade;"
		local i s
		for i in "${!addresses[@]}"; do echo "drop server if exists ${SCHEMA}_$i cascade;"; done
	} | at "$COORD" -f -
	for s in "${addresses[@]}"; do at "$s" -c "drop schema if exists $SCHEMA cascade"; done
}
