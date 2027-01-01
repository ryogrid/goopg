#!/usr/bin/env bash
#
# jit-bench.sh — TPC-H SF1 and TPC-DS SF0.25 with the JIT off, on and forced,
# in one server and one session (docs/design/jit/05-safety-and-testing.md §6).
#
# Usage:
#   scripts/jit-bench.sh --engine PATH --workload tpch|tpcds [options]
#
#   --engine PATH    goopg binary, or the prefix of a PostgreSQL installation
#   --workload W     tpch (SF1, 22 queries) or tpcds (SF0.25, 99 queries)
#   --runs N         measured runs per query and arm (default 5)
#   --queries LIST   e.g. 1,6,10-12 (default all)
#   --serial         max_parallel_workers_per_gather = 0
#   --arms LIST      default off,on,force; also force-noopt, or off,force-wait
#   --timeout SEC    statement_timeout per statement (default 120)
#   --out DIR        results (default tmp/jit-bench-out/<engine>-<workload>-<time>)
#   --keep DIR       keep the clone in DIR and use it again in later calls;
#                    the caller removes DIR
#   --port N         5535-5539 (default: the first free one)
#
# Quick check: --runs 1 --queries 1,6
#
# Arms:  off          jit=off
#        on           jit=on with the default thresholds
#        force        jit=on, jit_above_cost, jit_inline_above_cost and
#                     jit_optimize_above_cost = 0
#        force-noopt  jit=on, jit_above_cost=0, no inlining, no optimization
#        force-wait   as force, in a server that waits for the compiler
#                     (GOOPG_JIT_WAIT=1). goopg compiles in the background, so
#                     with force many short queries end before their kernels are
#                     there. This arm is the one for comparing results, not
#                     times: it counts the kernels that ran in the queries
#                     themselves (from the server's log) and fails if there are
#                     fewer than expected. Only goopg, and only beside off.
#
# Output in DIR: report.md, raw.tsv (every run), explain/ (JSON plans), server.log.
# Exit: 0 fine, 1 results differ between the arms, a query failed or too few
#       kernels ran, 2 usage,
#       3 refused (disk, port, source cluster), 4 setup failed or server lost,
#       130/143 interrupted. Timeouts are reported but are no failure.
#
# Data: always a private clone, removed at the end if --keep is not given. The
# reference clusters are only read. No ANALYZE anywhere; autovacuum is off.
#   goopg tpch    scripts/lib/tpch-private-clone.sh, as tpch-spotcheck.sh
#   goopg tpcds   file copy of the SF0.25 corpus, which must be stopped: waits
#                 for its gate to finish (JIT_BENCH_CLONE_WAIT, default 1200 s)
#   PG tpcds      pg_basebackup of :65438 (database tpcds025)
#   PG tpch       pg_dump of :65432 with statistics into a fresh cluster, because
#                 its pg_hba.conf admits no replication connection. Then VACUUM
#                 (not ANALYZE) for the visibility map. Page counts, and with
#                 them costs, differ a little from :65432; the plans were equal.
#
# Environment:
#   JIT_BENCH_DATA_ROOT  checkout with the bench data (default: the main tree of
#                        this repository, also from a worktree)
#   GOMEMLIMIT, GOGC     for goopg; default 12GiB and off, as bench/tpch/env_goopg.sh
#   LD_LIBRARY_PATH      given to the goopg server only
#
# Only one jit-bench measures at a time (lock); a second call waits.
set -euo pipefail
set -m # background jobs get their own process group, so that they can be ended whole

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

MIN_FREE_MB=20480
SHARED_BUFFERS=2048MB # as both TPC-H clusters and :65438
READY_TIMEOUT=180

say() { echo "jit-bench: $*" >&2; }
die() { local rc="$1"; shift; say "$*"; exit "${rc}"; }

ENGINE="" WORKLOAD="" RUNS=5 QUERIES="" SERIAL=0 ARMS="off,on,force" TIMEOUT=120 OUT="" KEEP="" PORT=""
while [[ $# -gt 0 ]]; do
    case "$1" in
    -h | --help) awk 'NR > 1 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"; exit 0 ;;
    --serial) SERIAL=1; shift; continue ;;
    --engine | --workload | --runs | --queries | --arms | --timeout | --out | --keep | --port)
        [[ $# -ge 2 && -n "$2" ]] || die 2 "$1 needs a value" ;;
    *) die 2 "unknown argument '$1' (see --help)" ;;
    esac
    case "$1" in
    --engine) ENGINE="$2" ;;
    --workload) WORKLOAD="$2" ;;
    --runs) RUNS="$2" ;;
    --queries) QUERIES="$2" ;;
    --arms) ARMS="$2" ;;
    --timeout) TIMEOUT="$2" ;;
    --out) OUT="$2" ;;
    --keep) KEEP="$2" ;;
    --port) PORT="$2" ;;
    esac
    shift 2
done
[[ "${WORKLOAD}" == tpch || "${WORKLOAD}" == tpcds ]] || die 2 "--workload must be tpch or tpcds"
[[ "${RUNS}" =~ ^[1-9][0-9]*$ ]] || die 2 "--runs must be a positive number"
[[ "${TIMEOUT}" =~ ^[1-9][0-9]*$ ]] || die 2 "--timeout must be a positive number of seconds"
[[ -z "${PORT}" || "${PORT}" =~ ^553[5-9]$ ]] || die 2 "--port must be 5535-5539"
if [[ -x "${ENGINE}/bin/postgres" ]]; then
    KIND=pg
    ENGINE="$(realpath "${ENGINE}")"
    ENGINE_BIN="${ENGINE}/bin/postgres"
elif [[ -f "${ENGINE}" && -x "${ENGINE}" ]]; then
    KIND=goopg
    ENGINE="$(realpath "${ENGINE}")"
    ENGINE_BIN="${ENGINE}"
else
    die 2 "--engine: '${ENGINE}' is neither a goopg binary nor a PostgreSQL prefix"
fi

KERNELS=() SERVER_ENV=() SERVER_ARGS=()
if [[ ",${ARMS}," == *,force-wait,* ]]; then
    [[ "${KIND}" == goopg && ( "${ARMS}" == off,force-wait || "${ARMS}" == force-wait,off ) ]] ||
        die 2 "force-wait is for goopg, with --arms off,force-wait"
    SERVER_ENV=(GOOPG_JIT_WAIT=1)
    SERVER_ARGS=(-c log_min_messages=debug1) # has a message for each kernel that ran
    min=1,1
    [[ -n "${QUERIES}" ]] || case "${WORKLOAD}" in tpch) min=22,800 ;; tpcds) min=97,750 ;; esac
    KERNELS=(-min-kernels "${min}")
fi

case "${KIND}-${WORKLOAD}" in
goopg-tpch) DB=tpch DBUSER=postgres ;;
goopg-tpcds) DB=postgres DBUSER=postgres ;;
pg-tpch) DB=tpch DBUSER=postgres ;;
pg-tpcds) DB=tpcds025 DBUSER=ryo ;;
esac

DATA_ROOT="${JIT_BENCH_DATA_ROOT:-$(dirname "$(git -C "${REPO_ROOT}" rev-parse --path-format=absolute --git-common-dir)")}"
PG_REF="${DATA_ROOT}/postgres/local_install" # client programs for goopg and the references
TPCH_SRC="${DATA_ROOT}/bench/tpch/runtime_goopg/data"
TPCDS_SRC="${DATA_ROOT}/bench/tpcds/runtime_goopg/data-sf025"
QUERY_DIR="${DATA_ROOT}/bench/tpcds/runtime_goopg/tpcds-data/queries" # as tpcds-sf025-regression.sh
[[ -x "${PG_REF}/bin/pg_isready" ]] || die 3 "no PostgreSQL client programs in ${PG_REF}"
[[ "${WORKLOAD}" == tpch || -d "${QUERY_DIR}" ]] || die 3 "no TPC-DS queries in ${QUERY_DIR}"

# Nothing of the caller's session may reach the servers or the clients.
SERVER_LDLP="${LD_LIBRARY_PATH:-}"
unset LD_LIBRARY_PATH PGHOST PGPORT PGUSER PGPASSWORD PGDATABASE PGOPTIONS PGDATA PGSERVICE PG_COLOR
GOMEMLIMIT_SERVER="${GOMEMLIMIT:-12GiB}" GOGC_SERVER="${GOGC:-off}"
unset GOMEMLIMIT GOGC

STAMP="$(date +%Y%m%d-%H%M%S)"
[[ -n "${OUT}" ]] || OUT="${REPO_ROOT}/tmp/jit-bench-out/${KIND}-${WORKLOAD}-${STAMP}"
mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"
[[ ! -e "${OUT}/raw.tsv" ]] || die 2 "${OUT} already has results"

WORK="" CLONE="" SERVER_PID="" CG_UNIT=""
JOBS=()

ref_env() { env LD_LIBRARY_PATH="${PG_REF}/lib" "$@"; }
port_listener() { ss -ltnpH "sport = :$1" 2>/dev/null; }
listener_pid() { port_listener "$1" | grep -oP 'pid=\K[0-9]+' | head -1 || true; }

# ------------------------------------------------------------------ cleanup
stop_server() {
    [[ -n "${SERVER_PID}" ]] || return 0
    local pid="" i
    if [[ "${KIND}" == goopg ]]; then
        # Only through the clone's own pid file, and only if that process runs on the clone.
        pid="$(head -1 "${CLONE}/postmaster.pid" 2>/dev/null || true)"
        if [[ "${pid}" =~ ^[0-9]+$ ]] && tr '\0' ' ' <"/proc/${pid}/cmdline" 2>/dev/null | grep -qF -- "${CLONE}"; then
            timeout 90 "${ENGINE_BIN}" stop -D "${CLONE}" >>"${OUT}/server.log" 2>&1 || true
        fi
    else
        kill -INT "${SERVER_PID}" 2>/dev/null || true
    fi
    for ((i = 0; i < 300; i++)); do
        kill -0 "${SERVER_PID}" 2>/dev/null || break
        sleep 0.2
    done
    if kill -0 "${SERVER_PID}" 2>/dev/null; then
        say "server did not stop, ending it"
        [[ "${KIND}" == pg ]] && kill -QUIT "${SERVER_PID}" 2>/dev/null && sleep 5
        [[ "${KIND}" == goopg ]] && systemctl --user stop "${CG_UNIT}.scope" >/dev/null 2>&1
        kill -KILL -- "-${SERVER_PID}" 2>/dev/null || true
    fi
    wait "${SERVER_PID}" 2>/dev/null || true
    [[ -z "${CG_UNIT}" ]] || systemctl --user stop "${CG_UNIT}.scope" >/dev/null 2>&1 || true
    [[ -z "${CG_UNIT}" ]] || systemctl --user reset-failed "${CG_UNIT}.scope" >/dev/null 2>&1 || true
    SERVER_PID=""
}

cleanup() {
    local rc=$? j
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    for j in "${JOBS[@]}"; do
        kill -TERM -- "-${j}" 2>/dev/null
        wait "${j}" 2>/dev/null
    done
    stop_server
    if [[ -n "${WORK}" ]]; then
        rm -rf "${WORK}"
    fi
    if [[ -n "${KEEP}" && -n "${CLONE}" && ! -e "${CLONE}.ready" ]]; then
        rm -rf "${CLONE}" # an unfinished clone is never kept
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

# job <command...> starts a command in the background; join <pid> waits for it.
# Waiting in the shell keeps the signal traps prompt.
job() {
    "$@" 9>&- &
    JOBS+=("$!")
}
join() {
    local rc=0 j left=()
    wait "$1" || rc=$?
    for j in "${JOBS[@]}"; do [[ "${j}" == "$1" ]] || left+=("${j}"); done
    JOBS=("${left[@]}")
    return "${rc}"
}

# ------------------------------------------------------------------- server
start_server() { # extra PostgreSQL arguments
    local i lpid
    [[ -z "$(port_listener "${PORT}")" ]] || die 3 "port ${PORT} is in use"
    if [[ "${KIND}" == goopg ]]; then
        local hba=()
        [[ -f "${CLONE}/pg_hba.conf" ]] && hba=(--hba "${CLONE}/pg_hba.conf")
        CG_UNIT="goopg-jit-bench-${PORT}"
        systemctl --user reset-failed "${CG_UNIT}.scope" >/dev/null 2>&1 || true
        env GOMEMLIMIT="${GOMEMLIMIT_SERVER}" GOGC="${GOGC_SERVER}" GOOPG_CG_UNIT="${CG_UNIT}" "${SERVER_ENV[@]}" \
            ${SERVER_LDLP:+LD_LIBRARY_PATH="${SERVER_LDLP}"} \
            "${SCRIPT_DIR}/goopg-test-run.sh" "${ENGINE_BIN}" start -D "${CLONE}" \
            --listen "127.0.0.1:${PORT}" "${hba[@]}" "${SERVER_ARGS[@]}" >>"${OUT}/server.log" 2>&1 9>&- &
    else
        "${ENGINE_BIN}" -D "${CLONE}" -c port="${PORT}" -c listen_addresses=127.0.0.1 \
            -c unix_socket_directories= -c autovacuum=off -c logging_collector=off "$@" \
            </dev/null >>"${OUT}/server.log" 2>&1 9>&- &
    fi
    SERVER_PID=$!
    for ((i = 0; i < READY_TIMEOUT * 5; i++)); do
        kill -0 "${SERVER_PID}" 2>/dev/null || break
        if ref_env "${PG_REF}/bin/pg_isready" -q -h 127.0.0.1 -p "${PORT}" -U "${DBUSER}" -d postgres 2>/dev/null; then
            # Another server could have taken the port: the listener must be the
            # process that the clone's pid file names.
            lpid="$(listener_pid "${PORT}")"
            [[ -n "${lpid}" && "${lpid}" == "$(head -1 "${CLONE}/postmaster.pid" 2>/dev/null)" ]] ||
                die 4 "the listener on ${PORT} (pid ${lpid:-?}) is not the server of ${CLONE}"
            return 0
        fi
        sleep 0.2
    done
    tail -20 "${OUT}/server.log" >&2 || true
    die 4 "server did not become ready (log: ${OUT}/server.log)"
}

# ------------------------------------------------------------------- clones
# need_space <MB> — refuse if a clone of that size leaves less than MIN_FREE_MB.
need_space() {
    local free
    free="$(df -Pm "$(dirname "${CLONE}")" | awk 'NR == 2 { print $4 }')"
    ((free - $1 >= MIN_FREE_MB)) ||
        die 3 "refused: ${free} MB free, the clone needs up to $1 MB, and ${MIN_FREE_MB} MB must stay free"
    say "disk: ${free} MB free, clone up to $1 MB"
}
dir_mb() { { du -sm "$1" 2>/dev/null || true; } | awk '{ print $1 }'; }

clone_goopg_tpch() {
    [[ -s "${TPCH_SRC}/PG_VERSION" ]] || die 3 "no cluster in ${TPCH_SRC}"
    need_space "$(dir_mb "${TPCH_SRC}")"
    job goopg_tpch_job
    join "${JOBS[-1]}" || die 4 "clone of ${TPCH_SRC} failed"
}
goopg_tpch_job() {
    trap - EXIT INT TERM HUP
    export LD_LIBRARY_PATH="${PG_REF}/lib" PATH="${PG_REF}/bin:${PATH}"
    # shellcheck source=lib/tpch-private-clone.sh
    source "${SCRIPT_DIR}/lib/tpch-private-clone.sh"
    TPCH_CLONE_USER=postgres PGPASSWORD=postgres \
        tpch_private_clone_snapshot "${TPCH_SRC}" "${CLONE}" 127.0.0.1 65433
}

# The corpus may be used by its gate, under this path or by a link to it.
corpus_busy() {
    local pid
    pid="$(head -1 "${TPCDS_SRC}/postmaster.pid" 2>/dev/null || true)"
    [[ -n "$(port_listener 65437)" ]] || { [[ "${pid}" =~ ^[0-9]+$ ]] && kill -0 "${pid}" 2>/dev/null; }
}
clone_goopg_tpcds() {
    local waited=0 limit="${JIT_BENCH_CLONE_WAIT:-1200}" before
    [[ -s "${TPCDS_SRC}/PG_VERSION" ]] || die 3 "no cluster in ${TPCDS_SRC}"
    [[ ! -e "${TPCDS_SRC}.HOLD" ]] || die 3 "refused: ${TPCDS_SRC} is under HOLD"
    need_space "$(dir_mb "${TPCDS_SRC}")"
    while :; do
        while corpus_busy; do
            ((waited % 60)) || say "the SF0.25 corpus is in use (:65437), waiting (${waited}/${limit} s)"
            ((waited < limit)) || die 3 "refused: ${TPCDS_SRC} is still in use after ${limit} s"
            sleep 5
            waited=$((waited + 5))
        done
        before="$(stat -c %Y.%i "${TPCDS_SRC}/global/pg_control")"
        job rsync -a --exclude=/postmaster.pid --exclude='*.sock' "${TPCDS_SRC}/" "${CLONE}/"
        join "${JOBS[-1]}" || die 4 "copy of ${TPCDS_SRC} failed"
        # A server that ran during the copy makes it inconsistent.
        if ! corpus_busy && [[ "$(stat -c %Y.%i "${TPCDS_SRC}/global/pg_control")" == "${before}" ]]; then
            return 0
        fi
        say "the corpus was started during the copy, copying again"
        rm -rf "${CLONE}"
    done
}

clone_pg_tpcds() {
    local mb
    mb="$(ref_env "${PG_REF}/bin/psql" -w -XAt -h 127.0.0.1 -p 65438 -U ryo -d postgres -c \
        "SELECT (SELECT sum(pg_database_size(oid)) FROM pg_database) / 1048576 + (SELECT sum(size) FROM pg_ls_waldir()) / 1048576")" ||
        die 3 "the reference :65438 does not answer"
    need_space "${mb%.*}"
    job "${ENGINE}/bin/pg_basebackup" -w -h 127.0.0.1 -p 65438 -U ryo -D "${CLONE}" -X fetch -c fast --no-manifest --no-sync
    join "${JOBS[-1]}" || die 4 "pg_basebackup of :65438 failed"
    rm -f "${CLONE}/postmaster.pid"
}

clone_pg_tpch() {
    local ref=(-h 127.0.0.1 -p 65432 -U postgres) mb dump="${WORK}/tpch.dump"
    local own=(-w -h 127.0.0.1 -p "${PORT}" -U postgres)
    export PGPASSWORD=postgres # bench/tpch/env.sh
    mb="$("${ENGINE}/bin/psql" -w -XAt "${ref[@]}" -d tpch -c "SELECT pg_database_size('tpch') / 1048576")" ||
        die 3 "the reference :65432 does not answer"
    need_space $((mb * 2 + 1024)) # database, dump and WAL
    job "${ENGINE}/bin/pg_dump" -w "${ref[@]}" -d tpch -Fd -j 4 -Z none --no-sync --statistics -f "${dump}"
    "${ENGINE}/bin/initdb" -U postgres -A trust -E UTF8 --locale=C --no-sync -D "${CLONE}" >>"${OUT}/server.log" 2>&1 9>&- ||
        die 4 "initdb failed"
    # The same settings as the reference, except where it listens.
    "${ENGINE}/bin/psql" -w -XAt "${ref[@]}" -d tpch >>"${CLONE}/postgresql.conf" -c \
        "SELECT name || ' = ' || quote_literal(current_setting(name)) FROM pg_settings
          WHERE source = 'configuration file' AND name NOT IN ('port', 'listen_addresses', 'unix_socket_directories')" ||
        die 4 "cannot read the settings of :65432"
    join "${JOBS[-1]}" || die 4 "pg_dump of :65432 failed"
    start_server -c fsync=off -c full_page_writes=off -c max_wal_size=8GB
    "${ENGINE}/bin/createdb" "${own[@]}" tpch || die 4 "createdb failed"
    job "${ENGINE}/bin/pg_restore" "${own[@]}" -d tpch -j 4 --no-owner --no-acl --exit-on-error "${dump}"
    join "${JOBS[-1]}" || die 4 "pg_restore failed"
    job "${ENGINE}/bin/psql" "${own[@]}" -Xq -d tpch -c VACUUM
    join "${JOBS[-1]}" || die 4 "VACUUM of the clone failed"
    [[ "$("${ENGINE}/bin/psql" "${own[@]}" -XAt -d tpch -c "SELECT count(*) > 50 FROM pg_stats WHERE schemaname = 'public'")" == t ]] ||
        die 4 "the clone has no column statistics"
    stop_server # the measured server is a fresh one
    rm -rf "${dump}"
    unset PGPASSWORD
}

# --------------------------------------------------------------------- main
exec 9>"${TMPDIR:-/tmp}/goopg-jit-bench.$(id -u).lock"
if ! flock -n 9; then
    say "another jit-bench is running, waiting for it"
    # In the background, so that a signal ends the waiting at once.
    flock 9 &
    wait $!
fi

if [[ -z "${PORT}" ]]; then
    for p in 5535 5536 5537 5538 5539; do
        [[ -n "$(port_listener "${p}")" ]] || { PORT="${p}"; break; }
    done
    [[ -n "${PORT}" ]] || die 3 "refused: ports 5535-5539 are all in use"
fi
[[ -z "$(port_listener "${PORT}")" ]] || die 3 "refused: port ${PORT} is in use"

mkdir -p "${REPO_ROOT}/tmp"
WORK="$(mktemp -d "${REPO_ROOT}/tmp/jit-bench.XXXXXX")"
if [[ -n "${KEEP}" ]]; then
    mkdir -p "${KEEP}"
    KEEP="$(realpath "${KEEP}")"
    case "${KEEP}/" in "${DATA_ROOT}/bench/"* | "${REPO_ROOT}/bench/"*) die 2 "--keep must not be under bench/" ;; esac
    CLONE="${KEEP}/${KIND}-${WORKLOAD}"
else
    CLONE="${WORK}/data"
fi

# The client is built while the clone is made; both end before the first query.
CLIENT="${WORK}/client"
build_client() { trap - EXIT INT TERM HUP; cd "${REPO_ROOT}" && go build -o "${CLIENT}" ./scripts/jit-bench; }
job build_client
BUILD_JOB="${JOBS[-1]}"
if [[ -e "${CLONE}.ready" ]]; then
    say "using the kept clone ${CLONE}"
else
    [[ ! -e "${CLONE}" ]] || { CLONE=""; die 3 "refused: ${KEEP}/${KIND}-${WORKLOAD} exists but is no finished clone"; }
    say "cloning ${WORKLOAD} for ${KIND} into ${CLONE}"
    "clone_${KIND}_${WORKLOAD}"
    if [[ "${KIND}" == goopg ]]; then
        printf "\n# jit-bench.sh\nautovacuum = off\nshared_buffers = %s\n" "${SHARED_BUFFERS}" >>"${CLONE}/postgresql.conf"
    fi
    [[ -z "${KEEP}" ]] || date -Iseconds >"${CLONE}.ready"
fi
join "${BUILD_JOB}" || die 4 "build of scripts/jit-bench failed"

client=("${CLIENT}" -port "${PORT}" -db "${DB}" -user "${DBUSER}" -password postgres -workload "${WORKLOAD}"
    -query-dir "${QUERY_DIR}" -queries "${QUERIES}" -runs "${RUNS}" -arms "${ARMS}" -timeout "${TIMEOUT}s" -out "${OUT}"
    -serial="$([[ ${SERIAL} == 1 ]] && echo true || echo false)" "${KERNELS[@]}")
"${client[@]}" -check || exit 2

say "starting ${KIND} on 127.0.0.1:${PORT}"
start_server
if [[ "${KIND}" == goopg ]]; then
    VERSION="goopg, GOGC=${GOGC_SERVER}, GOMEMLIMIT=${GOMEMLIMIT_SERVER}"
else
    VERSION="$("${ENGINE_BIN}" --version)"
fi
say "measuring (load average $(cut -d' ' -f1-3 /proc/loadavg)); results in ${OUT}"
rc=0
job "${client[@]}" -title "JIT benchmark: ${KIND}, ${WORKLOAD}" \
    -info "engine = ${ENGINE} (${VERSION}), sha256 $(sha256sum "${ENGINE_BIN}" | cut -c1-12)" \
    -info "date = $(date -Iseconds), CPUs = $(nproc), load average at the start = $(cut -d' ' -f1-3 /proc/loadavg)"
join "${JOBS[-1]}" || rc=$?
say "load average at the end: $(cut -d' ' -f1-3 /proc/loadavg); results: ${OUT}/report.md ${OUT}/raw.tsv"
exit "${rc}"
