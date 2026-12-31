#!/usr/bin/env bash
# llvm-env.sh — finds LLVM 23 and sets the cgo variables for the module jit/.
# Sourced by scripts/build-goopg-jit.sh, scripts/jit-gate.sh and
# scripts/setup-llvm23.sh.
#
# Looked for, in this order: $GOOPG_LLVM_PREFIX (if set, nothing else),
# ~/.local/opt/llvm-23 (scripts/setup-llvm23.sh), a system-wide llvm-23-dev.

LLVM23_DEFAULT_PREFIX="${HOME}/.local/opt/llvm-23"

# llvm_root_ok <root> — rc 0 when <root>/usr/lib/llvm-23 can be built against.
llvm_root_ok() {
    local p="${1%/}/usr/lib/llvm-23" l="${1%/}/usr/lib/x86_64-linux-gnu"
    grep -qE '^#define LLVM_VERSION_MAJOR 23$' "${p}/include/llvm/Config/llvm-config.h" 2>/dev/null \
        && [[ -e "${p}/include/llvm-c/Core.h" && -e "${p}/lib/libLLVM.so" && -e "${l}/libz3.so.4" ]]
}

# llvm_find_root — prints the root directory that holds usr/lib/llvm-23.
llvm_find_root() {
    local root
    if [[ -n "${GOOPG_LLVM_PREFIX:-}" ]]; then
        root="$(realpath -m "${GOOPG_LLVM_PREFIX}")"
        llvm_root_ok "${root}" && printf '%s\n' "${root}"
        return
    fi
    for root in "${LLVM23_DEFAULT_PREFIX}" /; do
        llvm_root_ok "${root}" && { printf '%s\n' "${root}"; return 0; }
    done
    return 1
}

# llvm_env_lines <root> — prints the export lines.
# libLLVM.so needs libz3.so.4 but has no run path to it, and the one of the
# executable does not count for a library's own dependencies. So the executable
# links libz3 itself; it then starts without LD_LIBRARY_PATH.
llvm_env_lines() {
    local root="${1%/}" p l
    p="${root}/usr/lib/llvm-23"
    l="${root}/usr/lib/x86_64-linux-gnu"
    printf 'export LLVM_PREFIX=%q\n' "${p}"
    printf 'export CGO_ENABLED=1\n'
    printf 'export CGO_CFLAGS=%q\n' "-O2 -g -I${p}/include"
    printf 'export CGO_CXXFLAGS=%q\n' "-O2 -g -I${p}/include"
    printf 'export CGO_LDFLAGS=%q\n' "-O2 -g -L${p}/lib -L${l} -Wl,-rpath,${p}/lib -Wl,-rpath,${l} -Wl,-rpath-link,${l} -Wl,--no-as-needed -l:libz3.so.4"
}

# llvm_env — exports them into this shell; rc 1 with a message if there is no LLVM 23.
llvm_env() {
    local root
    if ! root="$(llvm_find_root)"; then
        echo "LLVM 23 not found${GOOPG_LLVM_PREFIX:+ in GOOPG_LLVM_PREFIX=${GOOPG_LLVM_PREFIX}}; run scripts/setup-llvm23.sh or install llvm-23-dev" >&2
        return 1
    fi
    eval "$(llvm_env_lines "${root}")"
}
