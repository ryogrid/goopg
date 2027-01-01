#!/bin/bash
# S1 Lane L step 3 — the nested module jit/ (scripts/jit-gate.sh): vet, tests,
# race tests and the build of the server with the LLVM JIT. `go test ./...` of
# the root module does not reach it. A host without LLVM 23 fails the stage: a
# skipped gate must not look like a green night.
set -uo pipefail
source "${REPO_ROOT}/ci/batch/lib/common.sh"

mkdir -p "${RUN_DIR}/jit"
progress "S1.L" "jit start (unit=goopg-nightly-jit high=6G max=8G)"

rc=0
GOOPG_CG_UNIT=goopg-nightly-jit GOOPG_MEM_HIGH=6G GOOPG_MEM_MAX=8G \
GOOPG_MEM_SWAP_MAX=0 GOMEMLIMIT=5GiB \
    "${REPO_ROOT}/scripts/goopg-test-run.sh" \
    env "GOFLAGS=-p=${NIGHTLY_GO_P:-4}" \
    "${NIGHTLY_SRC_ROOT:-${REPO_ROOT}}/scripts/jit-gate.sh" \
    > "${RUN_DIR}/jit/go-test.log" 2>&1 || rc=$?

stop_scope goopg-nightly-jit
case ${rc} in
    0) progress "S1.L" "jit PASS"
       stage_status jit "pass" ;;
    3) progress "S1.L" "jit SKIP-BLOCKED — no LLVM 23 on this host, run scripts/setup-llvm23.sh"
       stage_status jit "fail(no-llvm)" ;;
    *) progress "S1.L" "jit FAIL (rc=${rc}) — see jit/go-test.log"
       stage_status jit "fail" ;;
esac
exit ${rc}
