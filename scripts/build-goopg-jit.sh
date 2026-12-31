#!/usr/bin/env bash
# build-goopg-jit.sh — builds the server with the LLVM JIT provider (module jit/).
#
# Usage: scripts/build-goopg-jit.sh [-o path]     (default: bin/goopg-jit)
#
# GOAMD64 and PGO are as in `make build` (GOAMD64=v1 for portability). LLVM 23
# is found by scripts/lib/llvm-env.sh (GOOPG_LLVM_PREFIX, scripts/setup-llvm23.sh).
# Exit code 3: there is no LLVM 23.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${REPO_ROOT}/bin/goopg-jit"
while getopts 'o:h' opt; do
    case "${opt}" in
        o) OUT="$(realpath -m "${OPTARG}")" ;;
        h) sed -n '2,9s/^# \{0,1\}//p' "$0"; exit 0 ;;
        *) echo "usage: $0 [-o path]" >&2; exit 2 ;;
    esac
done
shift $((OPTIND - 1))
[[ $# -eq 0 ]] || { echo "usage: $0 [-o path]" >&2; exit 2; }

# shellcheck source=lib/llvm-env.sh
source "${REPO_ROOT}/scripts/lib/llvm-env.sh"
llvm_env || exit 3

pgo=()
[[ -f "${REPO_ROOT}/default.pgo" ]] && pgo=(-pgo="${REPO_ROOT}/default.pgo")

# Built beside its place, checked, then moved: a running server keeps its file,
# and a binary that does not start never replaces one that does.
mkdir -p "$(dirname "${OUT}")"
new="${OUT}.new.$$"
trap 'rm -f "${new}"' EXIT
GOAMD64="${GOAMD64:-v3}" go build -C "${REPO_ROOT}/jit" -tags llvm_release "${pgo[@]}" -o "${new}" ./cmd/goopg

# It must start without LD_LIBRARY_PATH, and with one that names other libraries.
env -i "${new}" version >/dev/null || { echo "${OUT}: does not start with an empty environment" >&2; exit 1; }
if [[ -d "${REPO_ROOT}/postgres/local_install/lib" ]]; then
    env -i LD_LIBRARY_PATH="${REPO_ROOT}/postgres/local_install/lib" "${new}" version >/dev/null \
        || { echo "${OUT}: does not start with PostgreSQL's LD_LIBRARY_PATH" >&2; exit 1; }
fi
mv -f "${new}" "${OUT}"
echo "built ${OUT}"
