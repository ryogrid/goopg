#!/usr/bin/env bash
# capture-system-viewdefs.sh — record PostgreSQL 18.3's pg_get_viewdef text of
# the initdb system views (pg_catalog and information_schema) into
# internal/catalog/system_viewdefs.json, which goopg embeds and returns for
# those views (their bodies are PG's own deparsed rules; goopg's system views
# are virtual tables with no stored query). M0110-0001k.
#
# Usage: scripts/capture-system-viewdefs.sh <port>
#   <port> is a scratch PostgreSQL 18.3 cluster from postgres/local_install
#   (never a reference cluster). Only system views are read.
set -euo pipefail
port=${1:?usage: $0 <port of a scratch PG 18.3 cluster>}
repo=$(cd "$(dirname "$0")/.." && pwd)
psql="$repo/postgres/local_install/bin/psql"
out="$repo/internal/catalog/system_viewdefs.json"
ver=$("$psql" -X -At -h 127.0.0.1 -p "$port" -U postgres -d postgres -c "show server_version")
case "$ver" in 18.3*) ;; *) echo "server is $ver, want 18.3" >&2; exit 1 ;; esac
"$psql" -X -At -h 127.0.0.1 -p "$port" -U postgres -d postgres -c "
select jsonb_pretty(jsonb_object_agg(n.nspname || '.' || c.relname,
         jsonb_build_array(pg_get_viewdef(c.oid, false), pg_get_viewdef(c.oid, true))))
  from pg_class c join pg_namespace n on n.oid = c.relnamespace
 where c.relkind = 'v' and n.nspname in ('pg_catalog', 'information_schema')
   and c.oid < 16384" > "$out"
echo "wrote $out ($(grep -c '": \[' "$out") views)"
