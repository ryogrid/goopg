#!/usr/bin/env bash
# Regenerates syscat.tsv, the built-in catalog rows (OID below
# FirstGenbkiObjectId) that expression resolution reads, from a running
# PostgreSQL 18.3:
#
#   scripts/pgfdw-oracle.sh start syscat 5599
#   internal/parser/parsefunc/gen-syscat.sh -h 127.0.0.1 -p 5599 -U postgres
#   scripts/pgfdw-oracle.sh destroy syscat
#
# The arguments are passed to psql. The first column is the row kind; see
# loadSyscat for the rest.
set -euo pipefail
out="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/syscat.tsv"
psql -X -At -F $'\t' -d template1 -v ON_ERROR_STOP=1 "$@" >"$out.tmp" <<'SQL'
SELECT 'T', oid, typname, typlen, typcategory, typispreferred, typtype, typelem, typarray, typbasetype, typtypmod, typcollation,
       CASE typsubscript::text WHEN 'array_subscript_handler' THEN 'a' WHEN 'raw_array_subscript_handler' THEN 'r' WHEN '-' THEN '-' ELSE 'o' END,
       typmodin <> 0
  FROM pg_type WHERE oid < 10000 ORDER BY oid;
SELECT 'P', oid, proname, prokind, provolatile, proisstrict, proretset, provariadic, pronargdefaults, prorettype,
       prolang = 14, array_to_string(proargtypes::oid[], ','), procost,
       (SELECT string_agg(n, ',' ORDER BY i) FILTER (WHERE has) FROM (
          SELECT n, i, bool_or(n <> '') OVER () AS has FROM unnest(proargnames) WITH ORDINALITY u(n, i)
           WHERE coalesce(proargmodes[i], 'i') IN ('i', 'b', 'v')) x),
       pg_get_expr(proargdefaults, 0)
  FROM pg_proc WHERE oid < 10000 ORDER BY oid;
SELECT 'O', oid, oprname, oprkind, oprleft, oprright, oprresult, oprcom, oprnegate, oprcode::oid, oprcanmerge
  FROM pg_operator WHERE oid < 10000 ORDER BY oid;
SELECT 'C', castsource, casttarget, castfunc, castcontext, castmethod
  FROM pg_cast ORDER BY castsource, casttarget;
SELECT 'A', aggfnoid::oid, aggkind, aggnumdirectargs FROM pg_aggregate ORDER BY aggfnoid::oid;
SELECT 'R', rngtypid, rngsubtype, rngmultitypid, rngcollation FROM pg_range ORDER BY rngtypid;
SELECT 'L', oid, collname FROM pg_collation WHERE oid < 10000 ORDER BY oid;
SELECT 'B', c.opcintype, lt.amopopr, eq.amopopr, gt.amopopr
  FROM pg_opclass c
  JOIN pg_amop lt ON lt.amopfamily = c.opcfamily AND lt.amoplefttype = c.opcintype AND lt.amoprighttype = c.opcintype AND lt.amopstrategy = 1
  JOIN pg_amop eq ON eq.amopfamily = c.opcfamily AND eq.amoplefttype = c.opcintype AND eq.amoprighttype = c.opcintype AND eq.amopstrategy = 3
  JOIN pg_amop gt ON gt.amopfamily = c.opcfamily AND gt.amoplefttype = c.opcintype AND gt.amoprighttype = c.opcintype AND gt.amopstrategy = 5
 WHERE c.opcmethod = 403 AND c.opcdefault ORDER BY c.opcintype;
SQL
mv "$out.tmp" "$out"
