#!/usr/bin/env bash
# affected-packages.sh — emit the go-test package set affected by the STAGED
# index (git diff --cached, index vs HEAD), one package per line on stdout.
#
# Design: ci/design/test-gate-speedups/05-gate-scoping-and-cache-policy.md §2.
# Adopted 2027-01-01 by owner decision WITHOUT waiting for the sustained-green
# nightly precondition that §2 originally required; the detection-latency risk
# (an escaped regression hiding in an already-red nightly) is accepted and
# recorded there. CI and the nightly batch still run the FULL unit suite;
# this selection only scopes the per-commit units gate
# (scripts/ralph-precommit-test.sh Part 1).
#
# FAIL-OPEN CONTRACT: every ambiguous case widens to the FULL package set
# (go list ./...). The failure mode to design against is emitting too
# little, never too much. Widening prints
#   affected-packages.sh: auto-widen (<reason>)
# to stderr so the caller can record the reason in the units stamp.
#
# Pure-documentation paths are the ONLY thing allowed to select nothing:
# they are provably not build or test inputs. Everything else non-.go
# widens. An empty staged diff also selects nothing (the units stamp is
# bound to the staged code_tree, so an empty-selection PASS cannot cover a
# later-staged engine change; the caller additionally refuses an empty
# selection when engine files are staged).
#
# The caller intersects the output with its EXCLUDE list. An empty
# intersection means "run no go test" and is handled by the caller.
set -euo pipefail

cd "$(dirname "$0")/.."

full_set() { go list ./...; }
widen() { # <reason>
  echo "affected-packages.sh: auto-widen ($1)" >&2
  full_set
  exit 0
}

all_changed=$(git diff --cached --name-only)
if [ -z "$all_changed" ]; then
  echo "affected-packages.sh: empty staged diff — no packages" >&2
  exit 0
fi

doc_re='(\.md$|^docs/|^analysis/|^ci/design/)'
nondoc_changed=$(printf '%s\n' "$all_changed" | grep -vE "$doc_re" || true)
if [ -z "$nondoc_changed" ]; then
  echo "affected-packages.sh: doc-only staged diff — no packages" >&2
  exit 0
fi

# Auto-widen triggers — checked FIRST, before any selection logic:
#  (a) ANY non-doc, non-.go change: embedded assets (go:embed), testdata,
#      go.mod, scripts, build plumbing — the import graph sees none of
#      these. Simple and safe: widen.
#  (b) build/format-bearing .go paths: on-disk-format coupling without
#      imports (a codec change breaking a wire-protocol test) is invisible
#      to the import graph. _test.go files are EXEMPT from this trigger
#      (owner decision 2027-01-01): a test file does not change the
#      production on-disk format and is never imported by another package,
#      so a _test.go-only change there goes through normal closure
#      selection. A mixed production+test change still widens.
if printf '%s\n' "$nondoc_changed" | grep -qv '\.go$'; then
  widen "non-.go change"
fi
if printf '%s\n' "$nondoc_changed" | grep -v '_test\.go$' | grep -qE \
  '^internal/(catalog|storage|wal|access|config|initdb|mvcc|pglz|executor)/'; then
  widen "format-or-build-bearing path"
fi

# Changed .go files -> their packages; a path go list cannot resolve
# (deleted package, moved dir) widens rather than vanishing.
changed_pkgs=""
while read -r d; do
  [ -z "$d" ] && continue
  if [ "$d" = "." ]; then
    p=$(go list . 2>/dev/null) || widen "unresolvable changed path $d"
  else
    p=$(go list "./$d" 2>/dev/null) || widen "unresolvable changed path $d"
  fi
  changed_pkgs="$changed_pkgs $p"
done < <(printf '%s\n' "$nondoc_changed" | xargs -r -n1 dirname | sort -u)

# Breadth: more than 8 changed packages is a wide change; run everything.
# shellcheck disable=SC2086
[ "$(printf '%s\n' $changed_pkgs | grep -c .)" -gt 8 ] && widen "more than 8 changed packages"
# Changed files existed but no package resolved -> ambiguous: widen.
[ -z "${changed_pkgs// /}" ] && widen "no package resolved"

# Reverse-import closure over the TEST-EXPANDED graph. Plain {{.Deps}} is
# test-blind: it excludes TestImports/XTestImports, so a package whose
# *tests* import a changed package would never be selected. The synthetic
# test packages' .Deps ARE complete (transitive); .ForTest maps them back
# to the tested package.
go list -test -f '{{if .ForTest}}{{.ForTest}}{{else}}{{.ImportPath}}{{end}} {{join .Deps " "}}' ./... \
  | awk -v pkgs="$changed_pkgs" '
      BEGIN { n=split(pkgs, a, /[[:space:]]+/); for (i=1; i<=n; i++) if (a[i]!="") want[a[i]]=1 }
      { for (i=2; i<=NF; i++) if ($i in want) { print $1; next }
        if ($1 in want) print $1 }' | sort -u
