#!/usr/bin/env bash
#
# server.sh — start/stop/status for the TPC-DS benchmark servers.
#
# Manages three servers, all defined by bench/tpcds/env_tpcds.sh:
#   sf1   goopg, SF=1 cluster,   runtime_goopg/data,      port 65436
#   sf025  goopg, SF=0.25 cluster, runtime_goopg/data-sf025, port 65437
#   pg    PostgreSQL reference,  runtime/pgdata,          port 65438
#
# Every goopg start goes through the cgroup memory cap
# (scripts/goopg-test-run.sh) — an unbounded TPC-DS intermediate otherwise
# thrashes swap and trips the WSL2 system OOM killer. NEVER `pkill -f goopg`
# (it self-matches the invoking shell; exit 144).
#
# Modeled on scripts/csq-bench-server.sh (the TPC-H bench twin).
#
# Usage:
#   bench/tpcds/server.sh start  [sf1|sf025|pg]     # default sf1
#   bench/tpcds/server.sh stop   [sf1|sf025|pg|all]
#   bench/tpcds/server.sh status
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
source "${SCRIPT_DIR}/env_tpcds.sh"

READY_TIMEOUT="${TPCDS_READY_TIMEOUT:-180}"

die() { echo "FATAL: $*" >&2; exit 1; }

# rotate_log_generations <file> <keep> — move <file> to <file>.1, shifting the
# existing generations, dropping the oldest (classic N-generation rotator).
#
# Rotation for the sf025 log (owner item filed 2026-10-30 under M0122-0014):
# the plan channel appends ~138 MB of planner DP trace per capture and the
# shared log grew to 159 GB in six weeks (its `wc -l` alone took ~50 min;
# 1a7fddb3d filed this item; the 159 GB file was retired 2026-10-30 — manifest
# in tmp/retired-20261030/). The sweep harness now logs to per-run files it
# prunes itself (scripts/tpcds-sf025-regression.sh), so server.sh start is the
# remaining persistent writer of the shared path — rotate it on every start.
rotate_log_generations() {
    local base="$1" keep="$2" i
    [[ -e "${base}" ]] || return 0
    rm -f -- "${base}.${keep}"
    for ((i = keep - 1; i >= 1; i--)); do
        if [[ -e "${base}.${i}" ]]; then
            mv -f -- "${base}.${i}" "${base}.$((i + 1))"
        fi
    done
    mv -f -- "${base}" "${base}.1"
}

goopg_target() {
    # sets DATA / PORT / SCOPE / LOG for sf1|sf025
    case "$1" in
    sf1)  DATA="${TPCDS_PGDATA}";     PORT="${TPCDS_PORT}"; SCOPE="goopg-tpcds";     LOG="${TPCDS_GOOPG_LOG}" ;;
    sf025) DATA="${SF025_GOOPG_DATA}";  PORT="${SF025_PORT}";  SCOPE="goopg-tpcds-sf025"; LOG="${SF025_LOG}" ;;
    *)    die "unknown goopg target '$1' (sf1|sf025)" ;;
    esac
}

goopg_stop() {
    goopg_target "$1"
    "${GOOPG_BIN}" stop -D "${DATA}" >/dev/null 2>&1 && echo "tpcds-server: $1 stopped" || {
        rm -f "${DATA}/postmaster.pid"
        echo "tpcds-server: $1 was not running"
    }
    systemctl --user stop "${SCOPE}.scope" >/dev/null 2>&1 || true
    systemctl --user reset-failed "${SCOPE}.scope" >/dev/null 2>&1 || true
}

# refuse_rebuild_of_served_binary <own-datadir> — die when GOOPG_BIN is the
# pinned TPC-H reference binary, or when any live process OTHER than this
# target's own postmaster executes it: `go build -o` replaces the file and
# leaves that server's /proc/<pid>/exe "(deleted)".
refuse_rebuild_of_served_binary() {
    local own_data="$1" own_pid="" bin exe p
    bin="$(realpath -m "${GOOPG_BIN}")"
    [[ "${bin}" == "$(realpath -m "${REPO_ROOT}/bench/tpch/runtime_goopg/goopg-bin")" ]] \
        && die "GOOPG_BIN=${GOOPG_BIN} is the pinned :65433 reference binary — never rebuilt here; use the default tmp/goopg-tpcds-bin"
    own_pid="$(head -1 "${own_data}/postmaster.pid" 2>/dev/null || true)"
    for p in /proc/[0-9]*; do
        exe="$(readlink "${p}/exe" 2>/dev/null)" || continue
        exe="${exe% (deleted)}"
        [[ "${exe}" == "${bin}" ]] || continue
        [[ "${p#/proc/}" == "${own_pid}" ]] && continue
        die "GOOPG_BIN=${GOOPG_BIN} is being executed by pid ${p#/proc/} ($(tr '\0' ' ' <"${p}/cmdline" 2>/dev/null | cut -c1-160)) — rebuilding it would leave that server's exe (deleted); set GOOPG_BIN to a private path"
    done
    return 0
}

goopg_start() {
    goopg_target "$1"
    [[ -d "${DATA}" ]] || die "cluster missing: ${DATA} (see bench/tpcds/README.md for setup)"
    refuse_rebuild_of_served_binary "${DATA}"
    ( cd "${REPO_ROOT}" && go build -o "${GOOPG_BIN}" ./cmd/goopg )
    # Residency guard (2026-09-06). goopg turns shared_buffers into pool slots
    # as shared_buffers/8 (internal/goopgmain/main.go poolSlotsFromGUC), and a
    # postgresql.conf that leaves it commented falls back to the 128MB GUC
    # BootVal = 16384 slots. Both TPC-DS clusters were in exactly that state
    # while their working sets are 1.1 GiB (half-scale era) and 2.2 GiB (SF1): measured,
    # store_sales alone is 232MB — 1.8x the whole pool — and two scans of it
    # produced 59522 reads and 43138 evictions, so nothing was ever resident.
    # The PG TPC-DS reference runs at 2GB, so this also silently made any
    # goopg-vs-PG TPC-DS timing a 16x unfair comparison. Warn rather than fail:
    # a values-only gate is still valid on a thrashing pool, a timing arm is not.
    if ! grep -qE '^[[:space:]]*shared_buffers[[:space:]]*=' "${DATA}/postgresql.conf" 2>/dev/null; then
        echo "tpcds-server: WARNING — shared_buffers is not set in ${DATA}/postgresql.conf;" >&2
        echo "tpcds-server:   the cluster will use the 128MB default (16384 slots) against a" >&2
        echo "tpcds-server:   >1 GiB working set. Values gates stay valid; do NOT publish timing." >&2
    fi
    # Measurement convention (owner decision 2026-09-24): measurement clusters
    # carry work_mem explicitly in postgresql.conf (= 512MB on both engines) and
    # no session SET may override it. Warn when the conf leaves it implicit —
    # the effective value then silently follows the GUC BootVal instead.
    if ! grep -qE '^[[:space:]]*work_mem[[:space:]]*=' "${DATA}/postgresql.conf" 2>/dev/null; then
        echo "tpcds-server: WARNING — work_mem is not set in ${DATA}/postgresql.conf;" >&2
        echo "tpcds-server:   the measurement convention wants it written explicitly (512MB)." >&2
    fi
    goopg_stop "$1" >/dev/null
    if [[ "$1" == sf025 ]]; then
        rotate_log_generations "${LOG}" 5
    fi
    local hba_arg=()
    [[ -f "${DATA}/pg_hba.conf" ]] && hba_arg=(--hba "${DATA}/pg_hba.conf")
    echo "tpcds-server: starting $1 capped (scope ${SCOPE}) on ${TPCDS_HOST}:${PORT}"
    GOOPG_CG_UNIT="${SCOPE}" "${REPO_ROOT}/scripts/goopg-test-run.sh" \
        "${GOOPG_BIN}" start -D "${DATA}" \
        --listen "${TPCDS_HOST}:${PORT}" "${hba_arg[@]}" \
        >>"${LOG}" 2>&1 &
    local i
    for i in $(seq 1 "${READY_TIMEOUT}"); do
        if pg_isready -h "${TPCDS_HOST}" -p "${PORT}" -U "${TPCDS_SUPERUSER}" >/dev/null 2>&1; then
            echo "tpcds-server: $1 ready (log ${LOG})"
            return 0
        fi
        sleep 1
    done
    die "$1 did not become ready in ${READY_TIMEOUT}s — see ${LOG}"
}

pg_start() {
    [[ -d "${TPCDS_PG_DATA}" ]] || die "PG cluster missing: ${TPCDS_PG_DATA}"
    if pg_isready -h "${TPCDS_HOST}" -p "${TPCDS_PG_PORT}" >/dev/null 2>&1; then
        echo "tpcds-server: pg already running on :${TPCDS_PG_PORT}"
        return 0
    fi
    pg_ctl -D "${TPCDS_PG_DATA}" -l "${TPCDS_PG_LOG}" start
    local i
    for i in $(seq 1 60); do
        pg_isready -h "${TPCDS_HOST}" -p "${TPCDS_PG_PORT}" >/dev/null 2>&1 && {
            echo "tpcds-server: pg ready on :${TPCDS_PG_PORT} (log ${TPCDS_PG_LOG})"
            return 0
        }
        sleep 1
    done
    die "PostgreSQL did not become ready — see ${TPCDS_PG_LOG}"
}

pg_stop() {
    pg_ctl -D "${TPCDS_PG_DATA}" stop -m fast 2>/dev/null && echo "tpcds-server: pg stopped" \
        || echo "tpcds-server: pg was not running"
}

status_one() {
    local name="$1" port="$2"
    if pg_isready -h "${TPCDS_HOST}" -p "${port}" >/dev/null 2>&1; then
        echo "  ${name}  :${port}  UP"
    else
        echo "  ${name}  :${port}  down"
    fi
}

cmd="${1:-status}"
target="${2:-sf1}"
case "${cmd}" in
start)
    case "${target}" in
    pg) pg_start ;;
    *)  goopg_start "${target}" ;;
    esac
    ;;
stop)
    case "${target}" in
    pg)  pg_stop ;;
    all) goopg_stop sf1; goopg_stop sf025; pg_stop ;;
    *)   goopg_stop "${target}" ;;
    esac
    ;;
status)
    echo "tpcds-server status:"
    status_one "goopg sf1 " "${TPCDS_PORT}"
    status_one "goopg sf025" "${SF025_PORT}"
    status_one "postgres  " "${TPCDS_PG_PORT}"
    ;;
*)
    die "usage: server.sh {start|stop|status} [sf1|sf025|pg|all]"
    ;;
esac
