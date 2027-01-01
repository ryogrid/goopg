#!/usr/bin/env bash
# jit-gate.sh — gate for the nested module jit/ (the server with the LLVM JIT).
#
# Runs in jit/: go vet, go test with LLVM's debug checks of the bindings,
# go test -race with the release build of the bindings, the tests of
# internal/executor that run kernels with this provider in place of the
# interpreter, then scripts/build-goopg-jit.sh, which also starts the binary.
#
# Exit codes: 0 PASS, 1 FAIL, 3 there is no LLVM 23 (scripts/setup-llvm23.sh):
# "SKIP-BLOCKED: ..." is printed and nothing was tested, so it is not a pass.
# Every exit writes tmp/gate-stamps/jit-gate.json (scripts/lib/gate-stamp.sh);
# .githooks/commit-msg asks for it when jit/ or internal/jit/ changes. Stage
# first, then run the gate.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="${REPO_ROOT}/tmp/goopg-jit-gate-bin"
# shellcheck source=lib/gate-stamp.sh
source "${REPO_ROOT}/scripts/lib/gate-stamp.sh"
# shellcheck source=lib/llvm-env.sh
source "${REPO_ROOT}/scripts/lib/llvm-env.sh"

built=0
stamp_on_exit() {
    local rc=$? bin=""
    [[ "${built}" == 1 ]] && bin="${BIN}"
    gate_stamp_write jit-gate "$(gate_stamp_result_for_rc "${rc}" 3)" "${bin}"
    exit "${rc}"
}
trap stamp_on_exit EXIT

if ! reason="$(llvm_env 2>&1)"; then
    echo "SKIP-BLOCKED: ${reason}"
    exit 3
fi
llvm_env

step() { echo "jit-gate: $*"; "$@" || { echo "jit-gate: FAIL ($*)"; exit 1; }; }
step go vet -C "${REPO_ROOT}/jit" ./...
step go vet -C "${REPO_ROOT}/jit" -tags llvm_release ./...
step go test -C "${REPO_ROOT}/jit" ./...
step go test -C "${REPO_ROOT}/jit" -race -tags llvm_release ./...

# The root module cannot import the provider, so an overlay adds the file that
# does to its test package. The names are the same in each run, for the cache of
# test results.
work="${REPO_ROOT}/tmp/jit-gate"
mkdir -p "${work}"
printf 'go 1.27\n\nuse %s\nuse %s\n' "${REPO_ROOT}" "${REPO_ROOT}/jit" >"${work}/go.work"
cat >"${work}/provider.txt" <<'EOF'
package executor

import "github.com/goopg/goopg/jit/llvmjit"

func init() { testJitProvider = llvmjit.Provider }
EOF
printf '{"Replace": {"%s": "%s"}}\n' "${REPO_ROOT}/internal/executor/jit_gate_provider_test.go" "${work}/provider.txt" >"${work}/overlay.json"
step env GOWORK="${work}/go.work" go test -C "${REPO_ROOT}/jit" -overlay "${work}/overlay.json" \
    -run Jit github.com/goopg/goopg/internal/executor

step "${REPO_ROOT}/scripts/build-goopg-jit.sh" -o "${BIN}"
built=1
echo "jit-gate: PASS"
