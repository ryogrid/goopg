#!/usr/bin/env bash
# setup-llvm23.sh — unpacks LLVM 23.1.8 for the JIT build, without root.
#
# Usage: scripts/setup-llvm23.sh [--force]
#
# Into $GOOPG_LLVM_PREFIX (default ~/.local/opt/llvm-23): the library, the headers
# and libz3, from the packages pinned below. An existing LLVM 23 there is kept
# (--force replaces it), so a second run does nothing. Writes env.sh for
# shells that call `go` in jit/ directly.
#
# apt.llvm.org removes old builds. If the pinned one is gone, put the packages
# into $GOOPG_LLVM_DEBS, or pin new ones: package names, versions and SHA-256 are
# in https://apt.llvm.org/noble/dists/llvm-toolchain-noble-23/main/binary-amd64/Packages.
# A system-wide llvm-23-dev needs none of this (scripts/lib/llvm-env.sh).
#
# Env: GOOPG_LLVM_PREFIX, GOOPG_LLVM_DEBS=<directory with the .deb files>
set -euo pipefail

LLVM_POOL="https://apt.llvm.org/noble/pool/main/l/llvm-toolchain-23"
LLVM_VER="23.1.8~++20261215074230+8bd1f7f0e771-1~exp1~20261215074251.108"
Z3_POOL="http://archive.ubuntu.com/ubuntu/pool/universe/z/z3"
PACKAGES=(
    "${LLVM_POOL}/libllvm23_${LLVM_VER}_amd64.deb db429d708795d37738dfce574217e2d63714bc57c99380fc8ef30a86dc0f6d8b"
    "${LLVM_POOL}/llvm-23-dev_${LLVM_VER}_amd64.deb bd6749100fe814085faec8509e863809b2ef6d3c89918795462124cd13325c88"
    "${Z3_POOL}/libz3-4_4.8.12-3.1build1_amd64.deb 67ceb432593fe62afbaf3bd85c73d46c66fa19433a6b58326a3248162f139b19"
)

die() { echo "setup-llvm23: $*" >&2; exit 1; }

force=0
case "${1:-}" in
    "") ;;
    --force) force=1 ;;
    -h|--help) sed -n '2,18s/^# \{0,1\}//p' "$0"; exit 0 ;;
    *) die "unknown argument $1" ;;
esac

[[ "$(uname -sm)" == "Linux x86_64" ]] || die "only for x86-64 Linux"

# shellcheck source=lib/llvm-env.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/llvm-env.sh"
PREFIX="$(realpath -m "${GOOPG_LLVM_PREFIX:-${LLVM23_DEFAULT_PREFIX}}")"

write_env() {
    {
        echo "# LLVM 23 for the module jit/ of goopg; written by scripts/setup-llvm23.sh."
        llvm_env_lines "${PREFIX}"
    } > "${PREFIX}/env.sh.new.$$"
    mv -f "${PREFIX}/env.sh.new.$$" "${PREFIX}/env.sh"
}

if [[ "${force}" == 0 ]] && llvm_root_ok "${PREFIX}"; then
    [[ -e "${PREFIX}/env.sh" ]] || write_env
    echo "setup-llvm23: ${PREFIX} has LLVM 23 already"
    exit 0
fi
# Only a directory that this script or an LLVM unpacked the same way made is replaced.
if [[ -e "${PREFIX}" && -n "$(ls -A "${PREFIX}" 2>/dev/null)" && ! -d "${PREFIX}/usr/lib/llvm-23" ]]; then
    die "${PREFIX} exists and is not an LLVM 23 prefix"
fi

command -v dpkg-deb >/dev/null || die "dpkg-deb is needed to unpack the packages"
mkdir -p "$(dirname "${PREFIX}")"
work="$(mktemp -d "${PREFIX}.setup.XXXXXX")"
trap 'rm -rf "${work}"' EXIT
mkdir "${work}/root"
for entry in "${PACKAGES[@]}"; do
    url="${entry% *}" sum="${entry##* }"
    deb="${work}/${url##*/}"
    if [[ -n "${GOOPG_LLVM_DEBS:-}" ]]; then
        cp "${GOOPG_LLVM_DEBS}/${url##*/}" "${deb}" || die "${url##*/} is not in ${GOOPG_LLVM_DEBS}"
    else
        echo "setup-llvm23: ${url}"
        curl -fsSL --retry 3 -o "${deb}" "${url}" || die "download failed (see the head of this script)"
    fi
    echo "${sum}  ${deb}" | sha256sum -c --quiet - || die "${url##*/}: wrong SHA-256"
    # The static libraries are 390 MB, and the build does not use them.
    dpkg-deb --fsys-tarfile "${deb}" | tar -x -C "${work}/root" --exclude='*.a'
    rm -f "${deb}"
done
llvm_root_ok "${work}/root" || die "the unpacked packages are not complete"

if [[ -e "${PREFIX}" ]]; then
    mv "${PREFIX}" "${work}/old"
fi
mv "${work}/root" "${PREFIX}"
write_env
echo "setup-llvm23: LLVM 23.1.8 in ${PREFIX}"
