#!/usr/bin/env bash
# smoke-reuse.sh — let the per-commit pgbench smoke reuse an earlier PASS for
# the SAME goopg binary (test-thinning 2026-12-31,
# tmp/test-thinning-result-20261231.md). Sourced by
# scripts/ralph-precommit-test.sh.
#
# WHAT IS REUSED. The smoke's verdict is a function of the server binary, the
# pgbench client, the smoke script and its environment. When all of those are
# byte-identical to a run that passed less than SMOKE_REUSE_TTL_S ago (24 h),
# a re-run tests the same thing again. The commit's server binary HAS passed
# the smoke. That is the "cached PASS is a real PASS" rule of
# ci/design/test-gate-speedups/05 §1 rule 2, applied to the smoke.
#
# WHY THIS DOES NOT CONTRADICT 05 §3. 05 §3 rejected "skip on doc-only
# commits", because classifying a commit as doc-only from its file names is the
# affected-package problem on the highest-blast-radius gate. Nothing here is
# decided from file names. The key is the sha256 of the freshly built binary
# (`go build -buildvcs=false`: no VCS stamp, so the same sources give the same
# bytes). A change to anything that reaches the binary changes the key, and
# the smoke runs. That includes go:embed assets, build tags, GOFLAGS and the
# toolchain.
#
# EXTRA CONDITION (defence in depth; the review's suggestion). Reuse is allowed
# only when the commit stages no non-test file under internal/, cmd/ or jit/
# outside internal/testport/, the same set the commit-msg hook treats as engine code.
# So every engine commit still runs the full smoke for real. Reuse only
# covers commits that cannot change the binary anyway: tests, testport pins,
# docs, ralph state, scripts. A hand-written stamp therefore cannot let an
# engine change skip the smoke.
#
# WHAT IS LOST, STATED HONESTLY. Each re-run of the same binary was one more
# sample for a timing-dependent failure (the 40001 TPC-B concurrency class the
# hook was created for). Reuse drops those repeat samples. What remains: the
# smoke runs for real on every engine commit, at least once per 24 h for any
# binary, and the nightly pgbench stage (s=50 c=100 j=20, 3 x 180 s, gated on
# 0 failed transactions) runs every night.
#
# Stamp: tmp/gate-stamps/pgbench-smoke.json
#   {"gate":"pgbench-smoke","key":...,"binary_sha256":...,"result":"PASS|FAIL",
#    "epoch":...,"time":...}
# A FAIL overwrites an earlier PASS for the same key. Disable reuse with
# GOOPG_SMOKE_REUSE=0.

# A constant, deliberately not read from the environment: an exported value
# would silently extend the window and is not part of the key. (The self-test
# assigns it after sourcing.)
SMOKE_REUSE_TTL_S=86400

# smoke_reuse_key <repo-root> <goopg-binary> -- sha256 on stdout; NO output
# and rc!=0 on any failure (the caller then runs the smoke). Every step checks
# its own status: callers use `$(smoke_reuse_key ... || true)`, and bash
# disables errexit for anything on the left of `||`, so `set -e` here would
# not fail closed. The material is collected in a temp file first, so that a
# failed step cannot be hidden inside a pipeline into sha256sum.
smoke_reuse_key() {
    local root="$1" bin="$2" mat f pgb pgi lib out
    [ -n "${root}" ] && [ -n "${bin}" ] && [ -f "${bin}" ] && [ -r "${bin}" ] || return 1
    pgb="$(command -v pgbench)" || return 1
    pgi="$(command -v pg_isready)" || return 1
    mat="$(mktemp)" || return 1
    (
        printf 'goopg ' || exit 1
        sha256sum < "${bin}" || exit 1
        for f in "${root}/scripts/ralph-precommit-test.sh" "${root}/scripts/lib/smoke-reuse.sh" \
                 "${root}/scripts/goopg-test-run.sh" "${root}/.githooks/pre-commit" "${pgb}" "${pgi}"; do
            f="$(readlink -e "${f}")" || exit 1
            sha256sum "${f}" || exit 1
        done
        # The libpq the client tools load (pinned PG 18.3 install first).
        lib="$(ldd "${pgb}" | awk '$1 ~ /^libpq\.so/ {print $3; exit}')" || exit 1
        lib="$(readlink -e "${lib}")" || exit 1
        sha256sum "${lib}" || exit 1
        # Environment the server or the client reads.
        env | LC_ALL=C grep -E '^(GOOPG_|GOGC=|GOMEMLIMIT=|GODEBUG=|GOMAXPROCS=|PG|TZ=|LC_|LANG=|LOCPATH=|ZONEINFO=|LD_LIBRARY_PATH=)' \
            | LC_ALL=C grep -vE '^(GOOPG_SKIP_PRECOMMIT|GOOPG_SMOKE_REUSE)=' | LC_ALL=C sort
        exit 0
    ) > "${mat}" 2>/dev/null
    if [ $? -ne 0 ] || [ ! -s "${mat}" ]; then
        rm -f "${mat}"
        return 1
    fi
    out="$(sha256sum < "${mat}")" || { rm -f "${mat}"; return 1; }
    rm -f "${mat}"
    out="${out%% *}"
    [ "${#out}" -eq 64 ] || return 1
    printf '%s\n' "${out}"
}

# smoke_reuse_eligible <repo-root> — rc 0 when the staged set has no non-test
# file under internal/, cmd/ or jit/ outside internal/testport/. Inside the
# pre-commit hook `git diff --cached` sees the index being committed (git sets
# GIT_INDEX_FILE, including the temporary index of `git commit -- <paths>`).
# Fails closed: if git cannot list the index, the commit is not eligible.
smoke_reuse_eligible() {
    local root="$1" files f
    files="$(git -C "${root}" diff --cached --name-only --diff-filter=ACMRD 2>/dev/null)" || return 1
    while IFS= read -r f; do
        [ -n "${f}" ] || continue
        case "${f}" in
            internal/testport/*) continue ;;
            *_test.go|*/testdata/*) continue ;;
            internal/*|cmd/*|jit/*) return 1 ;;
        esac
    done <<<"${files}"
    return 0
}

# smoke_reuse_lookup <stamp-file> <key> — rc 0 when the stamp is a PASS for
# <key> written less than SMOKE_REUSE_TTL_S seconds ago. Prints the reason
# either way.
smoke_reuse_lookup() {
    python3 - "$1" "$2" "${SMOKE_REUSE_TTL_S}" <<'PY'
import json, sys, time
path, key, ttl = sys.argv[1], sys.argv[2], int(sys.argv[3])
try:
    d = json.load(open(path))
except Exception:
    print("no readable stamp"); sys.exit(1)
if d.get("key") != key:
    print("stamp is for another binary/client/environment"); sys.exit(1)
if d.get("result") != "PASS":
    print("stamp for this key is %s" % d.get("result")); sys.exit(1)
age = time.time() - float(d.get("epoch", 0))
if age < 0 or age > ttl:
    print("stamp is %.0f s old (TTL %d s)" % (age, ttl)); sys.exit(1)
print("PASS for this exact key %.0f s ago (%s)" % (age, d.get("time", "?")))
PY
}

# smoke_reuse_write <stamp-file> <key> <binary-sha256> <PASS|FAIL> — atomic.
smoke_reuse_write() {
    local path="$1" key="$2" bsha="$3" result="$4" tmpf
    mkdir -p "$(dirname "${path}")" 2>/dev/null || return 0
    tmpf="$(mktemp "${path}.XXXXXX" 2>/dev/null)" || return 0
    printf '{"gate": "pgbench-smoke", "key": "%s", "binary_sha256": "%s", "result": "%s", "epoch": %s, "time": "%s"}\n' \
        "${key}" "${bsha}" "${result}" "$(date +%s)" "$(date -Iseconds)" > "${tmpf}" \
        && chmod 0644 "${tmpf}" && mv -f "${tmpf}" "${path}" || rm -f "${tmpf}"
    return 0
}
