#!/bin/bash
# S1 Lane H step 1 — the oracle-port suite: the WHOLE internal/testport
# package with NO -run filter (ci/design/02 §A: 4 of the 60 must-pass rows are
# TestE2E_Failover*, which a TestPort_-only filter would silently skip).
# Covers the 60 port/yes rows + regress (232 subtests) + isolation (121).
#
# Sharded since 2026-12-23 (AI-20261223-011648-001): one 120 m invocation
# timed out every night from 2026-12-12 on, because the M0149 recovery and
# subscription TAP ports alone take ~2 h, so 161 of 663 tests, including
# TestPort_RegressSuite, never started. The package runs as four invocations,
# each with its own budget:
#   recovery      TestPort_Recovery*
#   subscription  TestPort_Subscription*
#   scripts       TestPort_*Scripts (the SQL-script oracles; they grow with
#                 almost every M0150 task)
#   rest          the complement (-skip of the three patterns above), so a new
#                 test always runs somewhere without being listed here.
# `scripts` was split off 2026-12-31: with it, `rest` no longer fits 120 m even
# on its own (the validation run was cut off with 176 of 971 tests not run).
#
# Parallel streams since 2026-12-31 (test-thinning,
# tmp/test-thinning-result-20261231.md). TESTPORT_STREAMS is a space-separated
# list of streams that run AT THE SAME TIME, each a comma-separated list of
# shards run in order. Default: "rest recovery,scripts,subscription".
# Shard times measured 2026-12-31 (two validation runs): recovery 54 min,
# scripts 37, subscription 36, rest 124, so ~2.1 h instead of ~4.2 h one after
# another. `rest` alone is as long as the other three together, so a third
# stream would save almost nothing.
# Nothing is dropped: every test still runs every night with the same cgroup
# caps and environment. TESTPORT_STREAMS="recovery,subscription,scripts,rest"
# gives the serial order.
#
# Why concurrent `go test` processes are safe here:
#   * ports: the cluster harnesses (testutil/cluster, pgcluster, and the
#     replcluster/pubsubcluster built on them) take ports from
#     internal/testutil/freeport, a cross-process flock reservation under
#     /tmp/goopg-test-ports. A few postgres_fdw tests pick a port with
#     net.Listen(":0") instead. They, and the only tests that use fixed-name
#     repo tmp/ dirs (pgoutput_interop, regress_wedge_probe), are all in the
#     `rest` shard, which never runs concurrently with itself.
#   * data dirs: t.TempDir() per test, unique per process.
#   * memory: each stream has its own transient scope with the same
#     high=6G/max=8G caps the serial shards had. goopg-test-run.sh puts every
#     scope under goopg-workloads.slice, whose aggregate MemoryHigh/Max
#     (22G/26G) bounds the sum (the 2026-09-18 global-OOM fix). Each stream
#     samples its scope's MemoryCurrent and the host's MemAvailable every
#     30 s into testport/mem-<stream>.log, so a memory problem is visible the
#     morning after.
#   * caches: go's build and test caches are safe for concurrent processes.
# Each shard writes its own log (testport/shard-<name>.log). At the end they
# are joined into go-test.log in the fixed order recovery, subscription,
# scripts, rest, so summarize.py parses one log exactly as before.
set -uo pipefail
source "${REPO_ROOT}/ci/batch/lib/common.sh"

mkdir -p "${RUN_DIR}/testport"
REGRESS_DIFF_DIR="${RUN_DIR}/testport/regress-diffs"
mkdir -p "${REGRESS_DIFF_DIR}"
TESTPORT_SHARD_TIMEOUT="${TESTPORT_SHARD_TIMEOUT:-120m}"
# rest has the largest share and grows; the budget only bounds a hang.
TESTPORT_REST_TIMEOUT="${TESTPORT_REST_TIMEOUT:-180m}"
TESTPORT_STREAMS="${TESTPORT_STREAMS:-rest recovery,scripts,subscription}"
# Scope-name prefix. A standalone/validation run MUST use its own prefix: on
# 2026-12-31 a fake-module test of this very script ran under the default
# name, failed to start its scope ("already loaded"), and then its stop_scope
# killed the live nightly's rest shard. run_shard now also refuses a unit that
# is already active and never stops a scope it did not start.
TESTPORT_UNIT_PREFIX="${TESTPORT_UNIT_PREFIX:-goopg-nightly-testport}"
progress "S1.H" "testport start (per-stream unit high=6G max=8G; streams='${TESTPORT_STREAMS}', timeout=${TESTPORT_SHARD_TIMEOUT} per shard, rest ${TESTPORT_REST_TIMEOUT})"

# Compile+run inside the pinned worktree when the orchestrator provides one
# (same live-tree build-break phantom class as units/race). The worktree's
# postgres/ gitlink is empty; run-nightly links the read-only oracle in, and
# the block below self-heals so a standalone stage run still finds fixtures.
TEST_ROOT="${NIGHTLY_SRC_ROOT:-${REPO_ROOT}}"
if [[ "${TEST_ROOT}" != "${REPO_ROOT}" && ! -e "${TEST_ROOT}/postgres/local_install" ]]; then
    rmdir "${TEST_ROOT}/postgres" 2>/dev/null || true
    ln -s "${REPO_ROOT}/postgres" "${TEST_ROOT}/postgres" 2>/dev/null \
        || echo "WARN: postgres oracle fixtures unavailable under ${TEST_ROOT} — tool/spec-dependent tests will skip"
fi

# Pinned PG 18.3 client tools (psql, pg_dump, pg_basebackup, ...) first on
# PATH, with their libpq, exactly like stage-pgbench.sh. The scheduler's
# environment has no postgres/local_install/bin on PATH. On 2026-12-31 that
# alone failed TestPort_AddColumnFillsRows, _CatalogIndexesUnderParallelDDL,
# _ConcurrentDDL, _ChangeAfterRollbackTo and _DropConstraintSurvivesRestart
# with `exec: "psql": executable file not found in $PATH`: harness failures
# reported as test failures.
if [[ -x "${REPO_ROOT}/postgres/local_install/bin/psql" ]]; then
    PATH="${REPO_ROOT}/postgres/local_install/bin:${PATH}"
    export LD_LIBRARY_PATH="${REPO_ROOT}/postgres/local_install/lib:${LD_LIBRARY_PATH:-}"
fi

# A reused RUN_DIR must not lend a dead stream the previous run's verdict:
# the join below reads shard-*.rc / shard-*.log.
rm -f "${RUN_DIR}"/testport/shard-*.log "${RUN_DIR}"/testport/shard-*.rc "${RUN_DIR}"/testport/mem-*.log

# Validate the stream spec: every shard exactly once, only known names.
declare -A seen=()
for stream in ${TESTPORT_STREAMS}; do
    IFS=',' read -ra shards <<< "${stream}"
    for sh in "${shards[@]}"; do
        case "${sh}" in recovery|subscription|scripts|rest) ;; *)
            progress "S1.H" "testport FAIL: unknown shard '${sh}' in TESTPORT_STREAMS='${TESTPORT_STREAMS}'"
            stage_status testport "fail(config)"; exit 2 ;;
        esac
        [[ -z "${seen[${sh}]:-}" ]] || {
            progress "S1.H" "testport FAIL: shard '${sh}' listed twice in TESTPORT_STREAMS"
            stage_status testport "fail(config)"; exit 2; }
        seen[${sh}]=1
    done
done
for sh in recovery subscription scripts rest; do
    [[ -n "${seen[${sh}]:-}" ]] || {
        progress "S1.H" "testport FAIL: shard '${sh}' missing from TESTPORT_STREAMS='${TESTPORT_STREAMS}' — it would silently not run"
        stage_status testport "fail(config)"; exit 2; }
done

# The four shards partition the package by construction: scripts excludes
# the two TAP prefixes, and rest is the complement of all three patterns.
SCRIPTS_RE='^TestPort_[A-Za-z0-9]*Scripts$'
shard_args() { # <shard> -> the go test selection flags
    case "$1" in
        recovery)     printf '%s\n' -run '^TestPort_Recovery' ;;
        subscription) printf '%s\n' -run '^TestPort_Subscription' ;;
        scripts)      printf '%s\n' -run "${SCRIPTS_RE}" -skip '^TestPort_(Recovery|Subscription)' ;;
        rest)         printf '%s\n' -skip "^TestPort_(Recovery|Subscription)|${SCRIPTS_RE}" ;;
    esac
}
shard_timeout() { # <shard> -> go test -timeout for it
    case "$1" in
        rest) printf '%s\n' "${TESTPORT_REST_TIMEOUT}" ;;
        *)    printf '%s\n' "${TESTPORT_SHARD_TIMEOUT}" ;;
    esac
}

# PGCTLTIMEOUT=60 is pg_ctl's own default start wait (DEFAULT_WAIT,
# src/bin/pg_ctl/pg_ctl.c). internal/testutil/cluster honours it, raising a
# test's normal start budget (20 s in most suites): under this lane's co-load a
# server still working through its catalog-heap reload overran 20 s
# (AI-20261023-005128-001; ~2 s on an idle host) and was filed as a regression.
run_shard() { # <shard> <unit>
    local label="$1" unit="$2" src=0 log="${RUN_DIR}/testport/shard-$1.log" t0=${SECONDS}
    local -a args
    local tmo
    mapfile -t args < <(shard_args "${label}")
    tmo="$(shard_timeout "${label}")"
    progress "S1.H" "testport shard ${label} start (unit=${unit})"
    echo "=== testport shard ${label}: go test -v -timeout ${tmo} ${args[*]} ./internal/testport/" > "${log}"
    if systemctl --user is-active --quiet "${unit}.scope" 2>/dev/null; then
        echo "testport shard ${label}: REFUSED — scope ${unit}.scope is already active (another run owns it); not starting and NOT stopping it" >> "${log}"
        echo 97 > "${RUN_DIR}/testport/shard-${label}.rc"
        progress "S1.H" "testport shard ${label} REFUSED: ${unit}.scope already active (rc=97)"
        return 0
    fi
    ( cd "${TEST_ROOT}" && \
      PGCTLTIMEOUT=60 \
      GOOPG_REGRESS_DIFF_DIR="${REGRESS_DIFF_DIR}" \
      GOOPG_CG_UNIT="${unit}" GOOPG_MEM_HIGH=6G GOOPG_MEM_MAX=8G \
      GOOPG_MEM_SWAP_MAX=0 GOMEMLIMIT=5GiB \
          "${REPO_ROOT}/scripts/goopg-test-run.sh" \
          go test -v -timeout "${tmo}" "${args[@]}" ./internal/testport/ \
    ) >> "${log}" 2>&1 8>&- || src=$?
    stop_scope "${unit}"
    echo "${src}" > "${RUN_DIR}/testport/shard-${label}.rc"
    progress "S1.H" "testport shard ${label} rc=${src} ($(( (SECONDS - t0) / 60 )) min)"
}

# mem_sampler <unit> <out> — every 30 s: time, scope MemoryCurrent (MiB),
# host MemAvailable (MiB). Runs until killed.
mem_sampler() {
    local unit="$1" out="$2" cur avail
    echo "# time scope_MiB host_MemAvailable_MiB (unit ${unit})" > "${out}"
    while sleep 30; do
        cur="$(systemctl --user show "${unit}.scope" -p MemoryCurrent --value 2>/dev/null)"
        [[ "${cur}" =~ ^[0-9]+$ ]] && cur=$(( cur / 1048576 )) || cur="-"
        avail="$(awk '/^MemAvailable:/ {print int($2/1024)}' /proc/meminfo)"
        echo "$(date +%T) ${cur} ${avail}" >> "${out}"
    done
}

# Unit names: the stream that contains `rest` keeps the historical
# ${TESTPORT_UNIT_PREFIX} (goopg-nightly-testport; run-nightly.sh's abort list
# stops it); any other stream gets ${TESTPORT_UNIT_PREFIX}-<first shard>
# (goopg-nightly-testport-recovery by default), which the abort list also
# names.
stream_pids=()
sampler_pids=()
cleanup_streams() {
    local p
    for p in "${sampler_pids[@]}"; do kill "${p}" 2>/dev/null || true; done
}
trap cleanup_streams EXIT
for stream in ${TESTPORT_STREAMS}; do
    IFS=',' read -ra shards <<< "${stream}"
    unit="${TESTPORT_UNIT_PREFIX}-${shards[0]}"
    [[ ",${stream}," == *",rest,"* ]] && unit="${TESTPORT_UNIT_PREFIX}"
    mem_sampler "${unit}" "${RUN_DIR}/testport/mem-${stream//,/-}.log" 8>&- &
    sampler_pids+=($!)
    (
        for sh in "${shards[@]}"; do
            run_shard "${sh}" "${unit}"
        done
    ) &
    stream_pids+=($!)
done
for p in "${stream_pids[@]}"; do wait "${p}" || true; done
cleanup_streams

# Join the shard logs in the fixed serial order for summarize.py, and take
# the first failing shard's rc as the stage rc (as the serial stage did).
: > "${RUN_DIR}/testport/go-test.log"
rc=0
for sh in recovery subscription scripts rest; do
    cat "${RUN_DIR}/testport/shard-${sh}.log" >> "${RUN_DIR}/testport/go-test.log" 2>/dev/null \
        || echo "=== testport shard ${sh}: NO LOG (stream died before the shard started)" >> "${RUN_DIR}/testport/go-test.log"
    src="$(cat "${RUN_DIR}/testport/shard-${sh}.rc" 2>/dev/null || echo 99)"
    if [[ ${rc} -eq 0 && "${src}" != "0" ]]; then
        rc="${src}"
    fi
done
# Peak memory per stream, for the morning-after view.
for f in "${RUN_DIR}"/testport/mem-*.log; do
    [[ -f "${f}" ]] || continue
    peak="$(awk 'NR>1 && $2 ~ /^[0-9]+$/ { if ($2 > m) m = $2 } END { print m+0 }' "${f}")"
    minavail="$(awk 'NR>1 { if (min == "" || $3 < min) min = $3 } END { print min+0 }' "${f}")"
    progress "S1.H" "testport $(basename "${f}" .log): scope peak ${peak} MiB, host MemAvailable min ${minavail} MiB"
done

# NOTE: the former GOOPG_WAL_CANONICAL=on "canonical resume lane" was removed
# when canonical WAL emission + the knob were deleted (docs/design/
# wal-native-pg-format/04-remove-canonical-and-pg-rmgr-dispatch.md). The
# real-PG-consumer tests it re-ran (TestE2E_FailoverGoopgToPG,
# TestE2E_ChecksumStreamingGoopgToPG, TestPort_PgWaldump002SaveFullpage,
# TestPort_PgWaldumpVacuumPruneRoundtrip, TestPort_WALPgWaldumpCompat) now
# unconditionally t.Skip (see .ralph/deferral_ledger.md) until the native->PG
# record-body content rewrite lands, so there is nothing to re-run.
if [[ ${rc} -eq 0 ]]; then
    progress "S1.H" "testport PASS"
    stage_status testport "pass"
else
    progress "S1.H" "testport FAIL (rc=${rc}) — see testport/go-test.log"
    stage_status testport "fail"
fi
exit ${rc}
