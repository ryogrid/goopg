#!/usr/bin/env bash
#
# ralph-precommit-test.sh — pre-commit gate for the Ralph agent. It mirrors
# the test-relevant steps of .github/workflows/test.yml so that what the loop
# commits is what CI would accept. Two parts run in order:
#
#   1. Unit/component Go suite — the "Run unit and component tests" CI step:
#      the whole module minus the cluster-backed packages that need a live
#      goopg/PostgreSQL server (those are exercised by other CI steps).
#
#   2. pgbench smoke — the CI pgbench steps: build goopg, init a throwaway
#      data directory, start the server, load the pgbench tables, then run the
#      standard / simple-update / select-only workloads against it.
#
# CI-only concerns (repo checkout, submodule git handling, Go toolchain + apt
# install) are intentionally omitted. Any failing/flaky test or a non-zero
# pgbench/server step fails the whole script (set -e), so the gate is red.
#
# Excluded packages in part 1 (kept in sync with the CI EXCLUDE list):
#   internal/testport               — full port suite, cluster-backed
#   internal/postmaster             — starts a goopg instance per test
#   internal/testutil/cluster       — crash recovery needs a cluster
#   internal/testutil/replcluster   — multi-node replication
#   internal/testutil/pgcluster     — upstream PostgreSQL cluster
#   internal/testutil/pubsubcluster — pub/sub multi-node
#   internal/testutil/tpch          — TPC-H parity against PostgreSQL
#   /bench/                         — benchmarks; smoke test run separately
#
# Overridable via env: RALPH_PRECOMMIT_PGPORT (default 5535, kept off the
# standard 5432 and off Ralph's 5433/5434 + perf 5533/5534 to avoid clashing
# with a server a concurrent loop may have running).
set -euo pipefail

# Always operate from the repository root, regardless of caller cwd, so
# `go list ./...` covers the whole module and relative paths resolve.
cd "$(dirname "$0")/.."

# Scope selector — three values, chosen to avoid running the same work twice
# across the manual pre-commit step and the commit hook:
#
#   full  (default) Part 1 (unit/component suite) AND Part 2 (pgbench smoke).
#   units           Part 1 only — the agent's mandatory manual pre-commit run.
#   smoke           Part 2 only — what .githooks/pre-commit runs on EVERY commit.
#
# Division of labour (no duplication): the agent runs `units` by hand to clear
# the affected-package unit suite (scripts/affected-packages.sh; full set on
# any ambiguous change, ~5 min warm test-cache / up to ~40 min cold) once per change;
# the commit hook runs `smoke` (~2-3 min
# pgbench) on every commit. Together that is full CI parity with each part run
# once. `full` remains for one-shot local runs (e.g. exercising pgbench yourself
# before committing a concurrency/executor change) — using it means the hook's
# `smoke` re-runs pgbench, which is harmless defense-in-depth, not required.
#
# Smoke reuse (2026-12-31, scripts/lib/smoke-reuse.sh): in the `smoke` scope a
# commit that stages no engine source (no non-test file under internal/ or
# cmd/ outside internal/testport/) reuses a PASS younger than 24 h for the
# byte-identical goopg binary, client tools, smoke script and environment.
# Engine commits always run it. GOOPG_SMOKE_REUSE=0 forces a run.
# The pgbench smoke is the CI-parity workload the Ralph loop was otherwise blind
# to (it only ran targeted `go test`, so the TPC-B concurrency regression class
# slipped straight through to CI). Override: RALPH_PRECOMMIT_SCOPE=units|smoke|full.
SCOPE="${RALPH_PRECOMMIT_SCOPE:-full}"

# --------------------------------------------------------------------------- #
# Part 1 — unit/component Go suite (full scope only)
# --------------------------------------------------------------------------- #
if [ "$SCOPE" = "smoke" ]; then
  echo "ralph-precommit-test.sh: SCOPE=smoke — skipping Part 1 (unit/component suite); running pgbench smoke only"
else

# Keep this pattern in sync with the EXCLUDE list in
# .github/workflows/test.yml ("Run unit and component tests").
# The internal/testutil/* entries are enumerated ONE BY ONE on purpose. Do not
# collapse them to a bare `internal/testutil`: internal/testutil/estimateaudit
# is a plain library with ordinary unit tests and must keep running in the
# gates. Collapsing the alternation would drop it silently.
EXCLUDE='internal/testport|internal/postmaster|internal/testutil/cluster|internal/testutil/replcluster|internal/testutil/pgcluster|internal/testutil/pubsubcluster|internal/testutil/tpch|/bench/'

# Build the package list on its own line so a `go list` failure (e.g. a
# package that fails to compile) is caught by `set -e`/`pipefail` instead of
# being swallowed inside a command substitution and yielding an empty,
# falsely-green run.
all_pkgs=$(go list ./... | grep -vE "$EXCLUDE")
if [ -z "$all_pkgs" ]; then
  echo "ralph-precommit-test.sh: no packages selected — refusing to report a green run" >&2
  exit 1
fi

# Affected-package selection (2027-01-01, owner decision; design:
# ci/design/test-gate-speedups/05 §2). Per commit, run only the packages
# whose tests could see the STAGED change: changed packages plus the
# reverse-import closure over the test-expanded graph
# (scripts/affected-packages.sh, fail-open: every ambiguous case widens to
# the full set). CI and the nightly batch still run the FULL suite; this
# scopes only this per-commit gate. The pgbench smoke (Part 2) is never
# selected away. RALPH_PRECOMMIT_UNITS=full forces the full set (the safe
# direction; for validation runs).
# The selection is intersected with the EXCLUDE-filtered set above. An
# empty intersection (doc-only / testport-only staged diff) runs no
# `go test` and stamps PASS with an empty selection — EXCEPT when engine
# files are staged (the commit-msg hook's units_needed predicate: any
# file under internal/ or cmd/ outside internal/testport/), where an
# empty selection is a FAIL stamp, never a green run.
units_selection=""
units_widen_reason=""
if [ "${RALPH_PRECOMMIT_UNITS:-affected}" = "full" ]; then
  pkgs="$all_pkgs"
  units_selection="widen:forced-full"
  echo "ralph-precommit-test.sh: units selection forced to the full set (RALPH_PRECOMMIT_UNITS=full)"
else
  sel_err="$(mktemp)"
  if sel_raw="$(scripts/affected-packages.sh 2>"$sel_err")"; then
    cat "$sel_err" >&2
    units_widen_reason="$(sed -n 's/^affected-packages\.sh: auto-widen (\(.*\))$/\1/p' "$sel_err" | head -n1)"
  else
    cat "$sel_err" >&2
    echo "ralph-precommit-test.sh: affected-packages.sh failed — widening to the full set (fail-open)" >&2
    sel_raw="$all_pkgs"
    units_widen_reason="selection-error"
  fi
  rm -f "$sel_err"
  if [ -n "$sel_raw" ]; then
    pkgs="$(printf '%s\n' "$all_pkgs" | grep -Fx -f <(printf '%s\n' "$sel_raw") || true)"
  else
    pkgs=""
  fi
  if [ -n "$units_widen_reason" ]; then
    units_selection="widen:$units_widen_reason"
  elif [ -n "$pkgs" ]; then
    units_selection="affected"
  else
    units_selection="empty"
  fi
fi
units_pkg_count=0
[ -n "$pkgs" ] && units_pkg_count="$(printf '%s\n' "$pkgs" | grep -c .)"
units_selection="$units_selection:$units_pkg_count:$(printf '%s\n' "$pkgs" | sha256sum | cut -d' ' -f1)"
echo "ralph-precommit-test.sh: units selection: $units_selection (full set: $(printf '%s\n' "$all_pkgs" | grep -c .) packages)"

# Units stamp (2026-12-31): tmp/gate-stamps/units.json records that THIS
# suite ran and passed on THIS staged engine code (scripts/lib/gate-stamp.sh:
# code_tree over `internal cmd go.mod go.sum` in the index, FAIL when the
# worktree differs from the index there). Until now, "units ran before the
# commit" was only the loop's word. The stamp makes it checkable afterwards.
# The commit-msg check that requires it is an owner patch
# (tmp/test-thinning-result-20261231.md). The code_tree is taken at the
# START as well: a suite takes 5-40 min, and if the staged code changes
# meanwhile, the end-of-run hash would name code the suite never compiled.
# The stamp is written right here, on PASS and on FAIL. Part 2 later replaces
# the EXIT trap, so this cannot live in one.
units_tree_start="$(git ls-files -s -- internal cmd go.mod go.sum | sha256sum | cut -d' ' -f1)"
# What `go test` compiles is the WORKTREE. The stamp names the INDEX. They
# must agree at the start and at the end: no unstaged edit (gate-stamp.sh
# checks that only at the end, so an edit reverted mid-run would slip by), and
# no untracked .go under internal/ or cmd/ (compiled by the suite, but absent
# from the index the stamp names; `git diff` never sees untracked files).
units_worktree_clean() {
  git diff --quiet -- internal cmd go.mod go.sum 2>/dev/null || return 1
  [ -z "$(git ls-files --others --exclude-standard -- internal cmd go.mod go.sum 2>/dev/null)" ] || return 1
  return 0
}
units_clean_start=1
units_worktree_clean || units_clean_start=0
# -timeout 20m (was 10m): internal/initdb alone takes 685-780 s in the nightly
# (tmp/test-duration-report-20261231.md), and the 10m limit produced false
# FAILs on initdb under load: once in loop 75 (.ralph/working_set.md
# 2026-12-31) and once in the test-thinning validation run the same night.
# A timeout only bounds how long a hang takes to detect. It asserts nothing.
# Engine-staged predicate, identical to the commit-msg hook's units_needed:
# any staged file under internal/ or cmd/ outside internal/testport/.
units_engine_staged=0
while read -r f; do
  case "$f" in
    internal/testport/*) ;;
    internal/*|cmd/*) units_engine_staged=1 ;;
  esac
done < <(git diff --cached --name-only)
units_empty_fail=0
if [ -z "$pkgs" ] && [ "$units_engine_staged" -eq 1 ]; then
  units_empty_fail=1
fi
units_rc=0
if [ -n "$pkgs" ]; then
  # shellcheck disable=SC2086
  go test -timeout 20m $pkgs || units_rc=$?
else
  echo "ralph-precommit-test.sh: no affected packages — skipping go test (smoke hook still runs)"
fi
# shellcheck source=lib/gate-stamp.sh
source scripts/lib/gate-stamp.sh
units_tree_end="$(git ls-files -s -- internal cmd go.mod go.sum | sha256sum | cut -d' ' -f1)"
export GATE_STAMP_SELECTION="$units_selection"
if [ "$units_empty_fail" -eq 1 ]; then
  gate_stamp_write units FAIL "" "units: engine files are staged but the affected-package selection is empty; refusing an empty-selection PASS (run with RALPH_PRECOMMIT_UNITS=full and investigate scripts/affected-packages.sh)"
elif [ "$units_rc" -ne 0 ]; then
  gate_stamp_write units FAIL "" "units: go test exited $units_rc; see the output above for the failing package"
elif [ "$units_clean_start" -ne 1 ] || ! units_worktree_clean; then
  gate_stamp_write units FAIL "" "units: unstaged or untracked engine files under internal/ cmd/ (at the start or the end): the suite compiled a tree that is not the index"
elif [ "$units_tree_start" != "$units_tree_end" ]; then
  gate_stamp_write units FAIL "" "units: the staged engine code changed while the suite ran (code_tree $units_tree_start -> $units_tree_end); re-run on the final index"
else
  gate_stamp_write units PASS
fi
unset GATE_STAMP_SELECTION
if [ "$units_empty_fail" -eq 1 ]; then
  exit 1
fi
if [ "$units_rc" -ne 0 ]; then
  exit "$units_rc"
fi

# --------------------------------------------------------------------------- #
# Part 1b — optional race detector pass (RALPH_PRECOMMIT_RACE=1 to enable)
#
# Runs the same package set under -race to catch data races specific to
# goopg's thread-parallel architecture.  Off by default because it adds
# ~5–10 min and is most valuable after changes to lock/mvcc/storage.
# Enable with: RALPH_PRECOMMIT_RACE=1 scripts/ralph-precommit-test.sh
# --------------------------------------------------------------------------- #
if [ "${RALPH_PRECOMMIT_RACE:-0}" = "1" ]; then
  if [ -n "$pkgs" ]; then
    echo "ralph-precommit-test.sh: Part 1b — race detector pass (RALPH_PRECOMMIT_RACE=1, same selected set as units)..."
    # shellcheck disable=SC2086
    go test -race -timeout 15m $pkgs
    echo "ralph-precommit-test.sh: race pass PASS"
  else
    echo "ralph-precommit-test.sh: Part 1b — race detector pass skipped (empty selection)"
  fi
fi

fi  # end Part 1 (skipped when SCOPE=smoke)

# --------------------------------------------------------------------------- #
# Part 2 — pgbench smoke against a live goopg server
#
# Mirrors the test.yml steps: build goopg, init a data dir, start the server,
# `pgbench -i` (load), then the standard / -N / -S workloads.
# --------------------------------------------------------------------------- #
if [ "$SCOPE" = "units" ]; then
  echo "ralph-precommit-test.sh: SCOPE=units — skipping Part 2 (pgbench smoke); the commit hook runs it"
else

# Pick a listen port that is actually free. A fixed port is unsafe here: a
# stray goopg/PostgreSQL left over from a crashed run (or a concurrent loop) may
# already hold it, in which case our `pg_isready` wait would connect to the
# WRONG server and the gate would falsely pass (pgbench against the stray) or
# fail confusingly ("could not read postmaster.pid"). So probe from the
# requested port upward and use the first free one.
port_in_use() {
  local p="$1"
  if command -v ss >/dev/null 2>&1; then
    # Compare the port field (last colon-separated token) of each LISTEN
    # socket's local address, so 127.0.0.1:P / *:P / [::]:P all match P.
    ss -ltn 2>/dev/null | awk -v port="$p" \
      'NR>1 { n=split($4,a,":"); if (a[n]==port) found=1 } END { exit(found?0:1) }' \
      && return 0
    return 1
  fi
  # Fallback when ss is unavailable: a successful TCP connect => in use.
  if (exec 3<>"/dev/tcp/127.0.0.1/$p") >/dev/null 2>&1; then
    exec 3>&- 3<&- 2>/dev/null || true
    return 0
  fi
  return 1
}

REQ_PORT="${RALPH_PRECOMMIT_PGPORT:-5535}"
PORT=""
for cand in $(seq "$REQ_PORT" $((REQ_PORT + 50))); do
  if ! port_in_use "$cand"; then PORT="$cand"; break; fi
done
if [ -z "$PORT" ]; then
  echo "ralph-precommit-test.sh: no free port in [$REQ_PORT, $((REQ_PORT + 50))]" >&2
  exit 1
fi
if [ "$PORT" != "$REQ_PORT" ]; then
  echo "ralph-precommit-test.sh: port $REQ_PORT busy; using free port $PORT instead"
fi

# Per-run-unique data dir / log / systemd scope. Two gate runs can overlap (e.g.
# a respawned Ralph loop committing — and thus firing its own pre-commit gate —
# while you commit). Fixed names would then collide: a shared data dir corrupts,
# and systemd refuses a second scope of the same name ("Unit
# ralph-precommit-goopg.scope was already loaded"), failing the gate spuriously.
# Suffixing with the PID keeps concurrent runs independent (the free-port probe
# above handles the listen-port half of the same hazard).
RUN_ID="$$"
DATADIR="tmp/ralph-precommit-goopg-data-$RUN_ID"
LOGFILE="tmp/ralph-precommit-goopg-$RUN_ID.log"
CG_UNIT="ralph-precommit-goopg-$RUN_ID"

# Prefer the project's pinned PG 18.3 client tools (pgbench / pg_isready) under
# postgres/local_install/bin when present — that is the compatibility oracle
# this repo standardises on (see .ralph/PROMPT.md). Fall back to whatever is on
# PATH (as CI does, where postgresql-client is apt-installed). The matching
# lib dir must lead LD_LIBRARY_PATH too: these binaries link libpq.so.5 and
# pick up an older system libpq otherwise (symbol-lookup error at startup).
if [ -x postgres/local_install/bin/pgbench ]; then
  PATH="$PWD/postgres/local_install/bin:$PATH"
  export LD_LIBRARY_PATH="$PWD/postgres/local_install/lib:${LD_LIBRARY_PATH:-}"
fi
for tool in pgbench pg_isready; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ralph-precommit-test.sh: required tool '$tool' not found on PATH or in postgres/local_install/bin" >&2
    exit 1
  fi
done

# server_pid is the real goopg PID (read from postmaster.pid), not the cap
# wrapper / shell job, so the teardown SIGKILLs the server itself.
server_pid=""
cleanup() {
  status=$?
  # A smoke that RAN and failed overwrites any earlier PASS for the same key
  # (scripts/lib/smoke-reuse.sh), so a later commit of the same binary cannot
  # reuse a PASS that a newer run contradicts.
  if [ "$status" -ne 0 ] && [ "${SMOKE_STARTED:-0}" = "1" ] && [ -n "${SMOKE_KEY:-}" ]; then
    smoke_reuse_write "$SMOKE_STAMP" "$SMOKE_KEY" "$SMOKE_BIN_SHA" FAIL
  fi
  # On a red gate, surface the server log (as CI does on failure) before we
  # tear everything down — otherwise the cause is lost with the data dir.
  if [ "$status" -ne 0 ] && [ -f "$LOGFILE" ]; then
    echo "ralph-precommit-test.sh: gate failed (exit $status); tail of $LOGFILE:" >&2
    tail -n 40 "$LOGFILE" >&2 || true
  fi
  # Force-terminate the goopg server we started, no matter how the script
  # exits (pgbench failure, Ctrl-C, or success). kill -KILL guarantees the
  # server is gone even if a graceful stop would hang, so no orphan server
  # lingers on the port for the next gate run.
  if [ -n "$server_pid" ] && kill -0 "$server_pid" 2>/dev/null; then
    kill -KILL "$server_pid" 2>/dev/null || true
  fi
  # Stop the transient memory-cap scope by name so its unit is reliably freed
  # for the next run (the GOOPG_CG_UNIT name is reused, and systemd refuses to
  # start a scope whose name is still in use). --collect usually reaps it once
  # the cgroup is empty, but doing it explicitly removes the race. No-op when
  # the run was uncapped (no scope) or systemctl is unavailable.
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user stop "${CG_UNIT}.scope" 2>/dev/null || true
    systemctl --user reset-failed "${CG_UNIT}.scope" 2>/dev/null || true
  fi
  # Drop the throwaway data dir (and this run's private binary) so a re-run
  # starts clean.
  rm -rf "$DATADIR"
  rm -f "${SMOKE_BIN:-/nonexistent-smoke-bin}"
}
trap cleanup EXIT INT TERM

mkdir -p tmp
rm -rf "$DATADIR"

# Build this run's own binary and run THAT one (bin/goopg is shared: a
# concurrent build could replace it mid-run). -buildvcs=false drops the VCS
# stamp, so the same sources give the same bytes, which is what the reuse key
# below hashes. Nothing in goopg reads its build info. bin/goopg is still
# refreshed from the same build, as before.
SMOKE_BIN="tmp/ralph-precommit-goopg-bin-$RUN_ID"
go build -buildvcs=false -o "$SMOKE_BIN" ./cmd/goopg
cp -f "$SMOKE_BIN" "bin/goopg.tmp.$RUN_ID" && mv -f "bin/goopg.tmp.$RUN_ID" bin/goopg

# Reuse an earlier PASS for this exact binary + client + script + environment
# (scripts/lib/smoke-reuse.sh: rationale, what is lost, what still covers it).
# Only in the hook's `smoke` scope, and only for a commit that stages no
# engine source. Every engine commit runs the smoke for real. Any failure to
# compute the key means "run the smoke".
# shellcheck source=lib/smoke-reuse.sh
source scripts/lib/smoke-reuse.sh
SMOKE_STAMP="tmp/gate-stamps/pgbench-smoke.json"
SMOKE_BIN_SHA="$(sha256sum "$SMOKE_BIN" | cut -d' ' -f1)"
SMOKE_KEY="$(smoke_reuse_key "$PWD" "$PWD/$SMOKE_BIN" 2>/dev/null || true)"
SMOKE_REUSED=0
if [ "$SCOPE" = "smoke" ] && [ "${GOOPG_SMOKE_REUSE:-1}" = "1" ] && [ -n "$SMOKE_KEY" ]; then
  if smoke_reuse_eligible "$PWD"; then
    if why="$(smoke_reuse_lookup "$SMOKE_STAMP" "$SMOKE_KEY")"; then
      SMOKE_REUSED=1
      echo "ralph-precommit-test.sh: smoke REUSED: no engine source staged, and $why — binary sha256 $SMOKE_BIN_SHA, key $SMOKE_KEY"
    else
      echo "ralph-precommit-test.sh: smoke reuse not possible ($why) — running the smoke"
    fi
  else
    echo "ralph-precommit-test.sh: engine source staged — running the smoke (reuse never applies to engine commits)"
  fi
fi

if [ "$SMOKE_REUSED" = "0" ]; then
SMOKE_STARTED=1

# Throwaway per-commit instance — skip the recursive durability fsync, exactly
# as upstream pg_regress does for its temp instance (pg_regress.c: initdb
# --no-clean --no-sync). The data dir is deleted in the EXIT trap.
"./$SMOKE_BIN" init --locale=C -D "$DATADIR" --no-sync

# Start the server under the memory cap (AGENT.md mandates that any goopg
# server / pgbench run go through scripts/goopg-test-run.sh on this WSL2 box;
# the wrapper degrades to an uncapped run with a warning where cgroup
# delegation is unavailable, e.g. CI).
GOOPG_CG_UNIT="$CG_UNIT" scripts/goopg-test-run.sh \
    "./$SMOKE_BIN" start -D "$DATADIR" --listen 127.0.0.1:"$PORT" \
    > "$LOGFILE" 2>&1 &

# Wait up to 30 s for the server to accept connections. PORT is passed through
# the environment (PGPORT) rather than interpolated into the bash -c string.
PGPORT="$PORT" timeout 30 bash -c \
  'until pg_isready -h 127.0.0.1 -U postgres -q; do sleep 1; done'

# Capture the real goopg PID for the SIGKILL teardown. By the time the server
# accepts connections it has written postmaster.pid (first line = pid).
server_pid="$(head -n1 "$DATADIR/postmaster.pid" 2>/dev/null || true)"
if [ -z "$server_pid" ]; then
  echo "ralph-precommit-test.sh: could not read goopg pid from $DATADIR/postmaster.pid" >&2
  exit 1
fi

# Load the pgbench tables, then run the three CI workloads.
pgbench -i              -h 127.0.0.1 -p "$PORT" -U postgres postgres
pgbench -T 30 -c 2 -j 2 -P 5    -h 127.0.0.1 -p "$PORT" -U postgres postgres
pgbench -T 30 -c 2 -j 2 -P 5 -N -h 127.0.0.1 -p "$PORT" -U postgres postgres
pgbench -T 30 -c 2 -j 2 -P 5 -S -h 127.0.0.1 -p "$PORT" -U postgres postgres

# All three workloads passed (set -e). Re-derive the key before stamping, so a
# script, client or environment change during the run cannot stamp the new
# state with the old verdict.
if [ -n "$SMOKE_KEY" ] && [ "$(smoke_reuse_key "$PWD" "$PWD/$SMOKE_BIN" 2>/dev/null || true)" = "$SMOKE_KEY" ]; then
  smoke_reuse_write "$SMOKE_STAMP" "$SMOKE_KEY" "$SMOKE_BIN_SHA" PASS
fi
fi  # end of the real smoke run (skipped when SMOKE_REUSED=1)

fi  # end Part 2 (skipped when SCOPE=units)

# --------------------------------------------------------------------------- #
# Part 3 — optional plan-diff gate (RALPH_PRECOMMIT_PLAN_DIFF=1 to enable)
#
# Runs `make plan-gate` which diffs EXPLAIN plans against the latest
# baseline snapshot. Only meaningful for planner/executor changes; off
# by default because it requires the TPC-H bench server on port 65433.
# Enable with: RALPH_PRECOMMIT_PLAN_DIFF=1 scripts/ralph-precommit-test.sh
# --------------------------------------------------------------------------- #
if [ "${RALPH_PRECOMMIT_PLAN_DIFF:-0}" = "1" ]; then
  echo "ralph-precommit-test.sh: Part 3 — plan-diff gate (RALPH_PRECOMMIT_PLAN_DIFF=1)..."
  make plan-gate
  echo "ralph-precommit-test.sh: plan-diff gate PASS"
fi

# Server teardown (kill -KILL) + data-dir cleanup run from the EXIT trap.
