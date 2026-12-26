#!/usr/bin/env bash
# Captures what the original postgres_fdw does with the expressions of the
# *.txt files, as the expected results of the Go tests:
#
#   export PGFDW_DATA_ROOT=$(mktemp -d)
#   scripts/pgfdw-oracle.sh start fixtures 5599
#   internal/contrib/postgresfdw/testdata/capture.sh "$(scripts/pgfdw-oracle.sh bindir)" 5599
#   scripts/pgfdw-oracle.sh destroy fixtures
#
# X.txt holds one expression per line; # starts a comment line. X.out gets, tab
# separated, the expression, the WHERE clause (quals.txt) or select list and
# rest (aggs.txt) of "Remote SQL", or "-" when nothing is sent, and "local" when
# a condition stays local. "error" means PostgreSQL rejects the expression and
# "const" that the plan has no foreign scan because the condition is constant.
# params.txt lists parameter types, a tab and a condition; its results come from
# a generic plan, with the parameters shown as EXPLAIN shows them. stmts.txt
# lists a name, a tab and a statement; stmts.out has every Remote SQL of it.
# EXPLAIN never connects, so the server needs no working address.
set -euo pipefail
cd "$(dirname "$0")"
BIN=$1 PORT=$2
DB=pgfdw_fixtures
psql() { "$BIN/psql" -h 127.0.0.1 -p "$PORT" -U postgres -XqAt -v ON_ERROR_STOP=1 "$@"; }

psql -d postgres -c "DROP DATABASE IF EXISTS $DB" -c "CREATE DATABASE $DB" \
	-c "ALTER DATABASE $DB SET timezone = 'America/New_York'"
{
	echo "CREATE EXTENSION postgres_fdw;"
	echo "CREATE SERVER s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (extensions 'postgres_fdw');"
	echo "CREATE USER MAPPING FOR CURRENT_USER SERVER s;"
	# The tables become foreign ones; everything else runs as it is.
	sed -e 's/^CREATE TABLE /CREATE FOREIGN TABLE /' \
		-e 's/ opt int,/ opt int OPTIONS (column_name '"'Remote Col'"'),/' \
		-e "s/w int);/w int) SERVER s OPTIONS (schema_name 'S 1', table_name 'T 2');/" \
		-e "s/^);/) SERVER s OPTIONS (schema_name 'S 1', table_name 'T 1');/" schema.sql
	cat <<'SQL'
ALTER EXTENSION postgres_fdw ADD OPERATOR === (int, int);
SELECT format('ALTER EXTENSION postgres_fdw ADD %s %s', CASE prokind WHEN 'a' THEN 'AGGREGATE' ELSE 'FUNCTION' END, oid::regprocedure) FROM pg_proc WHERE proname LIKE '%\_ext' \gexec
CREATE FUNCTION remote(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE j json; p json;
BEGIN
	EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) ' || q INTO j;
	p := j->0->'Plan';
	IF p->>'Node Type' <> 'Foreign Scan' THEN
		RETURN CASE WHEN p->>'Node Type' = 'Result' THEN 'const' ELSE '-' END;
	END IF;
	RETURN coalesce(substring(p->>'Remote SQL' FROM ' WHERE (.*)$'), '-') || E'\t' ||
		CASE WHEN p->>'Filter' IS NULL THEN '' ELSE 'local' END;
EXCEPTION WHEN OTHERS THEN
	RETURN 'error';
END $$;
CREATE FUNCTION remote_agg(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE j json; p json;
BEGIN
	EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) ' || q INTO j;
	p := j->0->'Plan';
	IF p->>'Node Type' <> 'Foreign Scan' THEN RETURN '-'; END IF;
	RETURN substring(p->>'Remote SQL' FROM '^SELECT (.*)$');
EXCEPTION WHEN OTHERS THEN
	RETURN 'error';
END $$;
CREATE FUNCTION remote_param(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE j json; types text[] := string_to_array(split_part(q, E'\t', 1), ',');
BEGIN
	SET LOCAL plan_cache_mode = force_generic_plan;
	DEALLOCATE ALL;
	EXECUTE format('PREPARE p(%s) AS SELECT c1 FROM ft WHERE %s', split_part(q, E'\t', 1), split_part(q, E'\t', 2));
	EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF, FORMAT JSON) EXECUTE p(' || array_to_string(array_fill('NULL'::text, ARRAY[cardinality(types)]), ',') || ')' INTO j;
	RETURN coalesce(substring(j->0->'Plan'->>'Remote SQL' FROM ' WHERE (.*)$'), '-');
END $$;
CREATE FUNCTION remote_stmt(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE l text; r text := '';
BEGIN
	SET LOCAL enable_hashjoin = off; -- the join goes to the server
	SET LOCAL enable_mergejoin = off;
	SET LOCAL enable_nestloop = off;
	FOR l IN EXECUTE 'EXPLAIN (VERBOSE, COSTS OFF) ' || split_part(q, E'\t', 2) LOOP
		r := r || coalesce(E'\t' || substring(l FROM 'Remote SQL: (.*)$'), '');
	END LOOP;
	RETURN substr(r, 2);
END $$;
SQL
} | psql -d $DB

run() { # file, wrapper function, statement prefix, suffix
	[[ -f $1.txt ]] || return 0
	grep -v -e '^#' -e '^$' "$1.txt" | while IFS= read -r e; do
		q=${e//\'/\'\'}
		printf "SELECT '%s' || E'\\\\t' || %s('%s%s%s');\n" "$q" "$2" "$3" "$q" "$4"
	done | psql -d $DB >"$1.out"
}
run quals remote 'SELECT c1 FROM ft WHERE ' ''
run aggs remote_agg 'SELECT ' ' FROM ft'
run params remote_param '' ''
run stmts remote_stmt '' ''
