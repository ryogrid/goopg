#!/usr/bin/env bash
# Private PostgreSQL 18.3 clusters with the ORIGINAL contrib/postgres_fdw, used
# as the oracle for goopg's built-in port (docs/design/postgres-fdw/09 §1).
#
#   scripts/pgfdw-oracle.sh build            build into tmp/pgfdw/inst (idempotent)
#   scripts/pgfdw-oracle.sh start NAME PORT  initdb (first time) and start a cluster
#   scripts/pgfdw-oracle.sh stop NAME        stop it
#   scripts/pgfdw-oracle.sh destroy NAME     stop it and delete its data directory
#   scripts/pgfdw-oracle.sh bindir           print the bin directory
#
# ./postgres is never modified: the install tree and the contrib source are copied.
# Data directories live in $PGFDW_DATA_ROOT (default tmp/pgfdw/data).
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
WORK="$ROOT/tmp/pgfdw"
INST="$WORK/inst"
DATA_ROOT=${PGFDW_DATA_ROOT:-$WORK/data}

die() { echo "pgfdw-oracle: $*" >&2; exit 1; }

build() {
    if [[ -f "$INST/lib/postgres_fdw.so" || -f "$INST/lib/postgresql/postgres_fdw.so" ]]; then
        return 0
    fi
    [[ -x "$ROOT/postgres/local_install/bin/pg_config" ]] ||
        die "postgres/local_install is missing (see AGENT.md)"
    mkdir -p "$WORK"
    rm -rf "$WORK/src"
    [[ -d "$INST" ]] || cp -a "$ROOT/postgres/local_install" "$INST"
    cp -a "$ROOT/postgres/contrib/postgres_fdw" "$WORK/src"
    make -C "$WORK/src" USE_PGXS=1 PG_CONFIG="$INST/bin/pg_config" install \
        >"$WORK/build.log" 2>&1 || die "build failed, see $WORK/build.log"
}

check_name() { [[ "${1:-}" =~ ^[a-z0-9_]+$ ]] || die "bad or missing cluster name"; }

start() {
    local name=${1:-} port=${2:-}
    check_name "$name"
    [[ "$port" =~ ^[0-9]+$ ]] || die "bad or missing port"
    [[ "$port" == 6543? ]] && die "ports 65430-65439 are reserved for the benchmark clusters"
    build
    local dir="$DATA_ROOT/$name"
    if [[ ! -f "$dir/PG_VERSION" ]]; then
        mkdir -p "$DATA_ROOT"
        "$INST/bin/initdb" -D "$dir" -U postgres -A trust -E UTF8 --locale=C --no-sync >"$DATA_ROOT/$name.initdb.log" 2>&1 ||
            die "initdb failed, see $DATA_ROOT/$name.initdb.log"
        cat >>"$dir/postgresql.conf" <<CONF
listen_addresses = '127.0.0.1'
unix_socket_directories = ''
fsync = off
autovacuum = off
log_statement = 'all'
log_line_prefix = '%a|'
max_prepared_transactions = 5
CONF
    fi
    # -w makes pg_ctl verify that OUR postmaster came up on this port.
    "$INST/bin/pg_ctl" -D "$dir" -l "$DATA_ROOT/$name.log" -o "-p $port" -w start >/dev/null ||
        die "start failed, see $DATA_ROOT/$name.log"
}

stop() {
    check_name "${1:-}"
    local dir="$DATA_ROOT/$1"
    if "$INST/bin/pg_ctl" -D "$dir" status >/dev/null 2>&1; then
        "$INST/bin/pg_ctl" -D "$dir" -m fast -w stop >/dev/null
    fi
}

case "${1:-}" in
build) build ;;
start) shift; start "$@" ;;
stop) shift; stop "$@" ;;
destroy) shift; stop "$@"; rm -rf "${DATA_ROOT:?}/$1" "$DATA_ROOT/$1.log" "$DATA_ROOT/$1.initdb.log" ;;
bindir) build; echo "$INST/bin" ;;
*) die "usage: $0 build | start NAME PORT | stop NAME | destroy NAME | bindir" ;;
esac
