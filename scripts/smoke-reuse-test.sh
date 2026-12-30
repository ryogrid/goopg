#!/usr/bin/env bash
# smoke-reuse-test.sh — self-test for scripts/lib/smoke-reuse.sh (the
# eligibility predicate, stamp lookup and write). It runs in a throwaway git
# repo; nothing touches this repository and no server is started.
# Usage: scripts/smoke-reuse-test.sh   (exit 0 = all cases pass)
set -uo pipefail
SRC="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/smoke-reuse.sh
source "$SRC/scripts/lib/smoke-reuse.sh"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
pass=0 fail=0
ok()  { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $*"; }
want() { # <0|1> <name> <cmd...>
  local w="$1" n="$2"; shift 2
  if "$@" >/dev/null 2>&1; then got=0; else got=1; fi
  [ "$got" = "$w" ] && ok || bad "$n: want rc=$w got rc=$got"
}

cd "$T" && git init -q . && git config user.email t@example.invalid && git config user.name t
mkdir -p internal/executor internal/testport/framework cmd/goopg docs scripts internal/x/testdata
for f in internal/executor/a.go internal/executor/a_test.go internal/testport/framework/h.go \
         internal/testport/p_test.go cmd/goopg/main.go docs/a.md scripts/s.sh internal/x/testdata/d.txt; do
  echo 1 > "$f"
done
git add -A && git commit -qm init

stage() { git reset -q; for f in "$@"; do echo 2 >> "$f"; git add "$f"; done; }
stage docs/a.md;                         want 0 "doc-only is eligible"            smoke_reuse_eligible "$T"
stage internal/executor/a_test.go;       want 0 "engine _test.go is eligible"     smoke_reuse_eligible "$T"
stage internal/testport/framework/h.go;  want 0 "testport non-test is eligible"   smoke_reuse_eligible "$T"
stage internal/x/testdata/d.txt;         want 0 "testdata is eligible"            smoke_reuse_eligible "$T"
stage scripts/s.sh docs/a.md;            want 0 "scripts+docs is eligible"        smoke_reuse_eligible "$T"
stage internal/executor/a.go;            want 1 "engine .go is NOT eligible"      smoke_reuse_eligible "$T"
stage cmd/goopg/main.go;                 want 1 "cmd .go is NOT eligible"         smoke_reuse_eligible "$T"
stage docs/a.md internal/executor/a.go;  want 1 "mixed doc+engine is NOT eligible" smoke_reuse_eligible "$T"
git reset -q; git rm -q --cached internal/executor/a.go
want 1 "engine deletion is NOT eligible" smoke_reuse_eligible "$T"
git reset -q
# Pathspec commit: the hook sees a temporary index (GIT_INDEX_FILE).
stage internal/executor/a.go
cp .git/index "$T/tmpindex"; git reset -q; echo 3 >> docs/a.md
GIT_INDEX_FILE="$T/tmpindex" git add docs/a.md
want 1 "temp index with engine .go is NOT eligible" env GIT_INDEX_FILE="$T/tmpindex" bash -c "source '$SRC/scripts/lib/smoke-reuse.sh'; smoke_reuse_eligible '$T'"
git reset -q

S="$T/stamp.json"
want 1 "no stamp -> no reuse" smoke_reuse_lookup "$S" k1
smoke_reuse_write "$S" k1 b1 PASS
want 0 "fresh PASS same key -> reuse" smoke_reuse_lookup "$S" k1
want 1 "fresh PASS other key -> no reuse" smoke_reuse_lookup "$S" k2
SMOKE_REUSE_TTL_S=0; sleep 1
want 1 "expired PASS -> no reuse" smoke_reuse_lookup "$S" k1
SMOKE_REUSE_TTL_S=86400
smoke_reuse_write "$S" k1 b1 FAIL
want 1 "FAIL overwrites PASS for the same key" smoke_reuse_lookup "$S" k1
printf 'not json' > "$S"
want 1 "corrupt stamp -> no reuse" smoke_reuse_lookup "$S" k1
printf '{"key":"k1","result":"PASS","epoch":%s}\n' "$(( $(date +%s) + 3600 ))" > "$S"
want 1 "future-dated stamp -> no reuse" smoke_reuse_lookup "$S" k1

echo "smoke-reuse-test: ${pass} passed, ${fail} failed"
[ "$fail" -eq 0 ]
