#!/bin/bash
# S1 Lane H step 1 — the oracle-port suite: the WHOLE internal/testport
# package with NO -run filter (ci/design/02 §A: 4 of the 60 must-pass rows are
# TestE2E_Failover*, which a TestPort_-only filter would silently skip).
# Covers the 60 port/yes rows + regress (232 subtests) + isolation (121).
#
# Sharded since 2026-12-23 (AI-20261223-011648-001): one 120 m invocation
# timed out every night from 2026-12-12 on, because the M0149 recovery and
# subscription TAP ports alone take ~2 h, so 161 of 663 tests, including
# TestPort_RegressSuite, never started. The package now runs as three
# sequential invocations, each with its own 120 m budget: TestPort_Recovery*,
# TestPort_Subscription*, and the complement (-skip of both prefixes), so the
# union is still the whole package with no -run filter on the rest. All three
# append to the same go-test.log, which summarize.py parses as one log.
set -uo pipefail
source "${REPO_ROOT}/ci/batch/lib/common.sh"

mkdir -p "${RUN_DIR}/testport"
REGRESS_DIFF_DIR="${RUN_DIR}/testport/regress-diffs"
mkdir -p "${REGRESS_DIFF_DIR}"
TESTPORT_SHARD_TIMEOUT="${TESTPORT_SHARD_TIMEOUT:-120m}"
progress "S1.H" "testport start (unit=goopg-nightly-testport high=6G max=8G; 3 shards, timeout=${TESTPORT_SHARD_TIMEOUT} each)"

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

rc=0
# PGCTLTIMEOUT=60 is pg_ctl's own default start wait (DEFAULT_WAIT,
# src/bin/pg_ctl/pg_ctl.c). internal/testutil/cluster honours it, raising a
# test's normal start budget (20 s in most suites): under this lane's co-load a
# server still working through its catalog-heap reload overran 20 s
# (AI-20261023-005128-001; ~2 s on an idle host) and was filed as a regression.
: > "${RUN_DIR}/testport/go-test.log"
run_shard() {
    local label="$1"; shift
    local src=0
    progress "S1.H" "testport shard ${label} start"
    echo "=== testport shard ${label}: go test -v -timeout ${TESTPORT_SHARD_TIMEOUT} $* ./internal/testport/" \
        >> "${RUN_DIR}/testport/go-test.log"
    ( cd "${TEST_ROOT}" && \
      PGCTLTIMEOUT=60 \
      GOOPG_REGRESS_DIFF_DIR="${REGRESS_DIFF_DIR}" \
      GOOPG_CG_UNIT=goopg-nightly-testport GOOPG_MEM_HIGH=6G GOOPG_MEM_MAX=8G \
      GOOPG_MEM_SWAP_MAX=0 GOMEMLIMIT=5GiB \
          "${REPO_ROOT}/scripts/goopg-test-run.sh" \
          go test -v -timeout "${TESTPORT_SHARD_TIMEOUT}" "$@" ./internal/testport/ \
    ) >> "${RUN_DIR}/testport/go-test.log" 2>&1 || src=$?
    stop_scope goopg-nightly-testport
    progress "S1.H" "testport shard ${label} rc=${src}"
    if [[ ${rc} -eq 0 && ${src} -ne 0 ]]; then
        rc=${src}
    fi
}
run_shard recovery -run '^TestPort_Recovery'
run_shard subscription -run '^TestPort_Subscription'
run_shard rest -skip '^TestPort_(Recovery|Subscription)'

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
