#!/usr/bin/env bash
# affected-packages-test.sh — self-test for scripts/affected-packages.sh
# (the fail-open selection behind the per-commit units gate). It builds a
# throwaway Go module in a temp git repo; nothing touches this repository.
# Usage: scripts/affected-packages-test.sh   (exit 0 = all cases pass)
set -uo pipefail
SRC="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
pass=0 fail=0
ok()  { pass=$((pass + 1)); }
bad() { fail=$((fail + 1)); echo "FAIL: $*"; }

cd "$T" && git init -q . && git config user.email t@example.invalid && git config user.name t
mkdir -p scripts internal/a internal/b internal/c internal/d internal/catalog internal/e docs
cp "$SRC/scripts/affected-packages.sh" scripts/
cat > go.mod <<'EOF'
module example.com/affectedtest

go 1.25.0
EOF
echo 'package a' > internal/a/a.go
echo 'package a' > internal/a/data.txt
printf 'package b\n\nimport _ "example.com/affectedtest/internal/a"\n' > internal/b/b.go
echo 'package c' > internal/c/c.go
printf 'package c\n\nimport (\n\t"testing"\n\n\t_ "example.com/affectedtest/internal/a"\n)\n\nfunc TestC(t *testing.T) {}\n' > internal/c/c_test.go
echo 'package d' > internal/d/d.go
echo 'package catalog' > internal/catalog/catalog.go
printf 'package catalog\n\nimport "testing"\n\nfunc TestCatalog(t *testing.T) {}\n' > internal/catalog/catalog_test.go
echo 'package e' > internal/e/e.go
echo '# doc' > docs/a.md
git add -A && git commit -qm init

run_sel() { # sets OUT (stdout) and ERR (stderr)
  OUT="$("$T/scripts/affected-packages.sh" 2>"$T/err")"; ERR="$(cat "$T/err")"
}
has()    { printf '%s\n' "$OUT" | grep -qx "$1"; }
hasnot() { ! has "$1"; }
stage()  { git reset -q; for f in "$@"; do echo '// change' >> "$f"; git add "$f"; done; }

A=example.com/affectedtest/internal/a
B=example.com/affectedtest/internal/b
C=example.com/affectedtest/internal/c
D=example.com/affectedtest/internal/d
CAT=example.com/affectedtest/internal/catalog

# (a) single-package change: closure = changed + importers + test importers.
stage internal/a/a.go; run_sel
if has "$A" && has "$B" && has "$C" && hasnot "$D"; then ok
else bad "single-package closure: got [$OUT]"; fi

# (b) non-.go change widens to the full set.
stage internal/a/data.txt; run_sel
if has "$D" && printf '%s' "$ERR" | grep -q 'auto-widen (non-.go change)'; then ok
else bad "non-.go widen: out=[$OUT] err=[$ERR]"; fi

# (c) format/build-bearing path widens.
stage internal/catalog/catalog.go; run_sel
if has "$D" && printf '%s' "$ERR" | grep -q 'auto-widen (format-or-build-bearing path)'; then ok
else bad "format-path widen: out=[$OUT] err=[$ERR]"; fi

# (c2) _test.go-only change under a format/build-bearing path does NOT
# widen: normal closure selection (catalog only here, d excluded).
stage internal/catalog/catalog_test.go; run_sel
if has "$CAT" && hasnot "$D" && ! printf '%s' "$ERR" | grep -q 'auto-widen'; then ok
else bad "format-path _test.go-only: out=[$OUT] err=[$ERR]"; fi

# (c3) mixed production .go + _test.go under a format path still widens.
stage internal/catalog/catalog.go internal/catalog/catalog_test.go; run_sel
if has "$D" && printf '%s' "$ERR" | grep -q 'auto-widen (format-or-build-bearing path)'; then ok
else bad "format-path mixed widen: out=[$OUT] err=[$ERR]"; fi

# (d) doc-only selects nothing.
stage docs/a.md; run_sel
if [ -z "$OUT" ]; then ok; else bad "doc-only: got [$OUT]"; fi

# (e) unresolvable changed path (deleted package) widens.
git reset -q; git rm -q internal/e/e.go; run_sel
if has "$D" && printf '%s' "$ERR" | grep -q 'auto-widen (unresolvable changed path'; then ok
else bad "unresolvable widen: out=[$OUT] err=[$ERR]"; fi
git reset -q --hard HEAD >/dev/null

# Empty staged diff selects nothing.
run_sel
if [ -z "$OUT" ]; then ok; else bad "empty diff: got [$OUT]"; fi

echo "affected-packages-test.sh: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
