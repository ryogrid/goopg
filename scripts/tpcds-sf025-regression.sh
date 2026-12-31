#!/usr/bin/env bash
# tpcds-sf025-regression.sh — fast TPC-DS regression gate on a quarter-size dataset.
#
# Motivation (2026-07-27): a full SF=1 goopg-vs-PG sweep costs 4-5 hours, almost
# all of it spent waiting out 16 known 600 s timeouts. This gate cuts the loop:
#
#   * dataset ~= SF 0.25 (see SAMPLING below), so completing queries run ~4x faster
#   * PostgreSQL executes each query ONCE via EXPLAIN (ANALYZE, TIMING OFF),
#     yielding the plan AND the authoritative row count in a single pass; the
#     result is cached in an oracle file and reused by every later goopg run
#   * the recurring cost is therefore ONE goopg pass against the cached oracle
#
# SAMPLING — why this is "SF 0.25相当" and not dsdgen output:
#   dsdgen's scale parameter is OPT_INT (integer GB; DSGen r_params.c:63), so a
#   true fractional scale cannot be generated. Instead the 7 fact tables of the
#   existing SF=1 TSVs are quartered by KEY PARITY (key % 4 == 0), dimensions kept whole:
#       store_sales / store_returns    ss_/sr_ticket_number % 4 == 0
#       catalog_sales / catalog_returns cs_/cr_order_number % 4 == 0
#       web_sales / web_returns        ws_/wr_order_number % 4 == 0
#       inventory                      inv_item_sk % 4 == 0
#   Parity on the SHARED key keeps every sales<->returns pair intact (a kept
#   ticket keeps all its line items and all its returns), so join semantics are
#   realistic. Correctness needs no official scale: PostgreSQL runs on the SAME
#   sampled data, and its row counts are the ground truth.
#
# QUERIES are the existing SF=1 PG-fixed files (tpcds-data/queries/query*.sql):
# reusing them keeps per-query knowledge comparable across scales. Skip policy
# matches the SF=1 sweep: Q36/Q70/Q86 are dsqgen artefacts that fail on PG too;
# additionally any query that errors on PG during oracle capture is excluded.
#
# Determinism: the goopg gate always runs S-cold (fresh server, no same-session
# ANALYZE). Statistics persist across restarts (pg_statistic + size sidecar,
# M0125-0029); since 2026-10-19 the corpus carries the PG reference's imported
# statistics (see cmd_load_goopg), so S-cold plans from PG's exact stats.
#
# Known hazards this script codifies (all bitten on 2026-07-27):
#   * sweep-tail collapse: GOGC=off + a 600 s timeout query leaves the heap at
#     GOMEMLIMIT and every later query thrashes GC -> goopg restarts after any
#     goopg TIMEOUT (RESTART_AFTER_TIMEOUT=1 default)
#   * orphaned PG backends: `timeout N psql` kills the CLIENT; the server keeps
#     executing -> after a PG-side timeout, backends older than the timeout are
#     reaped, with the victim set materialised BEFORE pg_terminate_backend (SQL
#     gives no WHERE evaluation order; the naive form killed a healthy backend)
#   * contamination: refuses to run while the SF=1 sweep harness is active
#     (override with FORCE=1)
#
# Usage:
#   scripts/tpcds-sf025-regression.sh build-data    # sample SF=1 TSVs -> SF0.25 TSVs
#   scripts/tpcds-sf025-regression.sh load-pg       # create+load PG db 'tpcds025' (:65438)
#   scripts/tpcds-sf025-regression.sh oracle        # PG plain run -> oracle.txt (rows+ck)
#   scripts/tpcds-sf025-regression.sh load-goopg    # init+load goopg cluster on :65437
#   scripts/tpcds-sf025-regression.sh sweep         # goopg run vs oracle (the recurring gate)
#   scripts/tpcds-sf025-regression.sh plans         # EXPLAIN-only plan capture + diff (~20 s)
#   scripts/tpcds-sf025-regression.sh delta [OLD [NEW]]  # named per-query status/runtime
#                                                  # delta between two archived reports
#                                                  # (defaults: the two newest); runs
#                                                  # nothing, costs nothing
#   scripts/tpcds-sf025-regression.sh all           # everything above, in order
#   scripts/tpcds-sf025-regression.sh status
#
# Env:
#   SF025_PORT=65437         goopg port (see bench/tpcds/env_tpcds.sh port map)
#   SF025_PG_DB=tpcds025      PostgreSQL database name
#   ORACLE_TIMEOUT=600      per-query timeout for PG oracle capture (one-time)
#   TIMEOUT_SEC=300         per-query timeout for the goopg sweep
#   RESTART_AFTER_TIMEOUT=1 bounce goopg after each goopg TIMEOUT
#   FORCE=1                 run even while the SF=1 sweep harness is active
#   QUERIES="35 46"         restrict oracle/sweep to a subset (SOLO probe mode);
#                           the sweep report is stamped "SUBSET PROBE" and is
#                           NOT a gate result. With 'oracle' it additionally
#                           requires SF025_ORACLE (it would truncate the fixture)
#   SF025_ORACLE=<path>      read/write the oracle fixture elsewhere
#   SF025_RESULTS_DIR=<dir>  redirect run artefacts (reports/plans); the oracle
#                           fixture stays where SF025_ORACLE points
#   SF025_NO_PLANS=1         skip the plan-shape channel appended to a sweep
#   SF025_NO_DELTA=1         skip the status-delta channel appended to a sweep
#   SF025_SWEEP_BASELINE=<p> diff the sweep's per-query status/runtime vector
#                           against <p> instead of the newest sweep-*.txt in the
#                           results dir; `none` skips the delta
#   PLAN_TIMEOUT=180        per-query timeout for the EXPLAIN-only plan capture
#   SF025_PLANS_BASELINE=<p> diff the capture against <p> instead of the newest
#                           plans-*.txt in the results dir; `none` skips the diff
#   SF025_PLAN_PIN=1         make the plan-shape tail channel BLOCKING (A-05
#                           TPC-DS plan pin): plan movement vs the baseline fails
#                           the sweep via tpcds-plan-diff.py --strict. Requires
#                           an explicit SF025_PLANS_BASELINE — the default
#                           floating newest-capture baseline would auto-accept
#                           the movement it just recorded, so an unset baseline
#                           under the pin is itself a FAIL. Accept a moved plan
#                           by blessing the new capture
#                           (SF025_PLANS_BASELINE=<that file>); bootstrap or
#                           suppress one run with SF025_PLANS_BASELINE=none.
#                           Default (unset): informational, never changes the
#                           exit status. No second channel: same capture, same
#                           diff tool, same baseline mechanism.
#   SF025_NO_BUILD=1         keep the binary already at GOOPG_BIN instead of
#                           rebuilding from the tree (bisect probes); the report
#                           says its provenance is unknown — see sf025_ensure_bin
#   GOOPG_TEST_BINARY=<path> run this server binary (as the Go tests do) for the
#                           whole run and build nothing, e.g. bin/goopg-jit. It
#                           overrides GOOPG_BIN. Such a sweep is no evidence for
#                           the tree, so it writes no gate stamp.
#   GOOPG_BIN=<path>        build/run this binary. Default is the lane-private
#                           tmp/goopg-sf025-bin (METHODLOGY3 04-actions H1(c)):
#                           the old default was the SHARED tmp/goopg-bench-bin,
#                           and rebuilding it under the live :65433 server left
#                           that server's /proc/<pid>/exe "(deleted)".
#   SF025_CG_UNIT=<name>    memory-cap scope of the server (default goopg-tpcds-sf025);
#                           give another worktree its own, the start stops a scope
#                           of the same name
#   SF025_LOG=<path>        server + plan-channel log. Default (unset) is a
#                           per-run file bench/tpcds/runtime_goopg/goopg.sf025-
#                           <ts>.log, pruned to the 10 newest — the shared
#                           default grew unbounded (159 GB in six weeks; owner
#                           item closed 2026-10-30, see the rotation note by
#                           the env source below).
#
# Exit codes / gate stamp (H2/H5): `sweep` exits 0 PASS, 1 FAIL (correctness
# failure or operational error), 3 SKIP-BLOCKED (the sweep compared ZERO
# queries — e.g. every query TIMEOUT or SKIP — which is not a pass). A full
# `sweep` (no QUERIES= subset) writes tmp/gate-stamps/tpcds-sf025.json on
# every exit; other subcommands and subset probes write no stamp. The stamp
# reads PASS only when MISMATCH=CKMISMATCH=ERROR=TIMEOUT=0 and the plan pin did
# not fail; an otherwise-passing sweep with TIMEOUT>0 stamps FAIL-TIMEOUT (the
# exit code stays 0 — timeouts remain non-fatal for the exit status).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"
# H1(c): lane-private binary by default. Set BEFORE sourcing env_tpcds.sh,
# whose `${GOOPG_BIN:-tmp/goopg-tpcds-bin}` default then keeps it; an explicit
# caller GOOPG_BIN still wins. (env_tpcds.sh's own default is now the
# lane-private tmp/goopg-tpcds-bin; the nightly stage uses its own.)
GOOPG_BIN="${GOOPG_BIN:-${REPO_ROOT}/tmp/goopg-sf025-bin}"
if [[ -n "${GOOPG_TEST_BINARY:-}" ]]; then
    # A relative path is taken from the repository root (internal/testutil/serverbin).
    GOOPG_BIN="${GOOPG_TEST_BINARY}"
    [[ "${GOOPG_BIN}" == /* ]] || GOOPG_BIN="${REPO_ROOT}/${GOOPG_BIN}"
    [[ -x "${GOOPG_BIN}" ]] || { echo "FATAL: GOOPG_TEST_BINARY=${GOOPG_TEST_BINARY} is not executable" >&2; exit 1; }
    SF025_NO_BUILD=1
fi
# SF025 log rotation (owner item filed 2026-10-30 under M0122-0014): capture a
# caller's SF025_LOG BEFORE sourcing env_tpcds.sh — its `${SF025_LOG:-…}`
# default is indistinguishable from a caller value after the source.
SF025_LOG_CALLER="${SF025_LOG:-}"
# shellcheck source=/dev/null
source "${REPO_ROOT}/bench/tpcds/env_tpcds.sh"
# shellcheck source=lib/gate-stamp.sh
source "${SCRIPT_DIR}/lib/gate-stamp.sh"
# planner_flags_body — the generated provenance stamp (M0127-P5.9-q); see
# sf025_planner_flags_line below.
# shellcheck source=/dev/null
source "${SCRIPT_DIR}/planner-flags.sh"

# sf025_prune_logs — retention for the per-run sweep logs: keep the 10 newest
# goopg.sf025-<ts>.log (worst case ~10 x 138 MB = 1.4 GB), delete the rest.
sf025_prune_logs() {
    local keep=10 victim
    while IFS= read -r victim; do
        if [[ -n "${victim}" ]]; then
            rm -f -- "${victim}"
        fi
    done < <(ls -1t "${TPCDS_RUNTIME_DIR}"/goopg.sf025-*.log 2>/dev/null | tail -n +$((keep + 1)))
    # Same retention for the plan channel's per-capture trace extracts
    # (plans-<ts>.flow.log and the retired knob arm's plansknob-<ts>.flow.log,
    # ~200 MB each, up to 30 GB): they are read once by
    # flow-convergence.py at capture time and their summary is appended to
    # flow-convergence.tsv, so only recent ones are worth keeping. Never pruned
    # before 2026-12-21: 1712 of them reached 284 GB, filled the disk to 100%,
    # and the loop parked. The small plans-<ts>.txt captures (plan baselines,
    # ~0.5 MB each) are NOT touched.
    while IFS= read -r victim; do
        if [[ -n "${victim}" ]]; then
            rm -f -- "${victim}"
        fi
    done < <(ls -1t "${SF025_RESULTS_DIR}"/plans*-*.flow.log 2>/dev/null | tail -n +$((keep + 1)))
    return 0
}

# Log rotation (owner item filed 2026-10-30 under M0122-0014, closed same day):
# the plan channel appends ~138 MB of planner DP trace per capture, so the
# SHARED default log grew to 159 GB in six weeks — its `wc -l` alone outlasted
# the loop's 60-minute command budget (1a7fddb3d). Each gate invocation now
# logs to its OWN timestamped file, so a sweep's server writes, its restart
# bounces and its plan-capture DP trace all land in one bounded artefact, and
# sf025_prune_logs caps the accumulation. A caller-supplied SF025_LOG= keeps
# the 1a7fddb3d manual-probe convention and is never pruned-restricted.
if [[ -z "${SF025_LOG_CALLER}" ]]; then
    SF025_LOG="${TPCDS_RUNTIME_DIR}/goopg.sf025-$(date +%Y%m%d-%H%M%S).log"
    export SF025_LOG
fi
sf025_prune_logs

# Dirs/ports come from env_tpcds.sh: TPCDS_TOOLS, SF025_DATA_DIR,
# SF025_GOOPG_DATA, SF025_PORT (65437), SF025_PG_DB, SF025_LOG.
SRC_DATA_DIR="${TPCDS_DATA_DIR}"                   # SF=1 TSVs (input)
QDIR="${TPCDS_QUERY_DIR}"                          # SF=1 PG-fixed queries (reused)
OUTDIR="${SF025_RESULTS_DIR}"                       # env-overridable (env_tpcds.sh)
# The oracle is a GIT-TRACKED FIXTURE, not a run artefact: it stays in the
# canonical results dir even when SF025_RESULTS_DIR is redirected to a scratch
# dir for a one-off probe. Only 'oracle' (re-capture) writes it.
ORACLE="${SF025_ORACLE:-${TPCDS_RUNTIME_DIR}/tpcds-results-sf025/oracle.txt}"  # q|status|rows|ck|secs
ORACLE_TIMEOUT="${ORACLE_TIMEOUT:-600}"
# Value checksum (M0124-0005). Both engines' results go through the SAME parser
# and the SAME normalisation, so "same ck" means "same answer" and nothing else.
CKSUM="${SCRIPT_DIR}/tpcds-result-checksum.py"
TIMEOUT_SEC="${TIMEOUT_SEC:-300}"
CG_UNIT="${SF025_CG_UNIT:-goopg-tpcds-sf025}"

# dsqgen artefacts that fail on upstream PG too. Empty since M0146-0140:
# Q36/Q70/Q86 failed only because tpcds-setup.sh's subquery wrapper swallowed
# their `limit 100;` (now scripts/tpcds_fix_loch_queries.py).
PG_SKIP="${PG_SKIP:-}"
# Queries PG answers but goopg cannot run yet. The oracle still captures PG's
# rows and ck, under status SKIP_ENGINE_GAP, so the sweep skips them (any
# non-OK status is a skip) and the fix flips the row to OK without a new PG
# run. Empty since M0146-0143 flipped Q70 (an aggregate used only inside a
# window's ORDER BY was never collected) to OK.
ENGINE_GAP="${ENGINE_GAP:-}"

GOOPG_PSQL="psql -h ${TPCDS_HOST} -p ${SF025_PORT} -U ${TPCDS_SUPERUSER} -d postgres"
PG_PSQL="psql -h ${TPCDS_HOST} -p ${TPCDS_PG_PORT} -U ${TPCDS_PG_USER} -d ${SF025_PG_DB}"
PG_ADMIN="psql -h ${TPCDS_HOST} -p ${TPCDS_PG_PORT} -U ${TPCDS_PG_USER} -d postgres"

# The 25 real tables (mirrors tpcds-load.sh's filter).
TABLES="call_center catalog_page catalog_returns catalog_sales customer \
customer_address customer_demographics date_dim household_demographics \
income_band inventory item promotion reason ship_mode store store_returns \
store_sales time_dim warehouse web_page web_returns web_sales web_site"

# table -> parity-sampling key column (facts only; dims copied whole)
sample_key() {
    case "$1" in
    store_sales)      echo ss_ticket_number ;;
    store_returns)    echo sr_ticket_number ;;
    catalog_sales)    echo cs_order_number ;;
    catalog_returns)  echo cr_order_number ;;
    web_sales)        echo ws_order_number ;;
    web_returns)      echo wr_order_number ;;
    inventory)        echo inv_item_sk ;;
    *)                echo "" ;;
    esac
}

log() { echo "[$(date +%H:%M:%S)] $*"; }
die() { echo "FATAL: $*" >&2; exit 1; }

# query_list — which queries 'oracle' and 'sweep' iterate over.
#
# Default is the full 1..99 gate. QUERIES restricts it to a subset (comma-,
# space- or newline-separated, e.g. QUERIES=35 or QUERIES="35 45,46"), which is
# what makes a SOLO probe possible: M0124-0004 needed Q35 alone on a fresh
# server at a 900 s budget, and before this existed the only way to reach it was
# a ~1 h full sweep whose 34 preceding queries also perturbed the server's heap.
# A subset run is a PROBE, not a gate result — cmd_sweep stamps the report so a
# later reader cannot mistake a 1-query summary for a passing gate.
query_list() {
    if [[ -n "${QUERIES:-}" ]]; then
        tr ',' ' ' <<<"${QUERIES}" | tr -s '[:space:]' '\n' | grep -E '^[0-9]+$' || true
    else
        seq 1 99
    fi
}

# guard_sf1_sweep — refuse to run while another benchmark owns the host.
#
# The original check covered only the sibling SF=1 harness. On 2026-07-29
# (M0124-0004) that proved to be the smaller half of the problem: the **nightly
# CI batch** (`ci/batch/run-nightly.sh`) fires at 00:00 and its TPC-H stage runs
# a capped goopg server on :65434 for HOURS — measured at 112% CPU and 7.5 GiB
# RSS, 5 h into the run. It shares nothing with the TPC-DS clusters by port or
# data dir, so nothing stopped a "solo, fresh server" TPC-DS probe from landing
# on top of it, and two fast-gate sweeps (2026-07-29 00:47 and 03:38) plus the
# M0124-0004 Q35 probes were all taken against that background before anyone
# noticed. Timings taken that way are not comparable to a quiet-host baseline,
# which is the one property every M0124/M0125 measurement depends on.
#
# The nightly is detected by its driver scripts rather than by its port, so a
# lane change cannot silently re-open the hole.
guard_sf1_sweep() {
    [[ "${FORCE:-0}" == "1" ]] && return 0
    local procs
    procs=$(bench_foreign_procs)   # ancestor-filtered; see env_tpcds.sh
    if grep -q '[b]ash scripts/tpcds-bench-compare.sh' <<<"${procs}"; then
        die "the SF=1 sweep harness is running — this would contaminate its timings (FORCE=1 to override)"
    fi
    if grep -qE 'ci/batch/(run-nightly\.sh|stages/)' <<<"${procs}"; then
        die "the nightly CI batch is running (ci/batch) — its TPC-H stage saturates CPU/RAM for hours and would contaminate these timings (FORCE=1 to override)"
    fi
}

# Ordinal (1-based) of column $2 in table $1, parsed from tpcds.sql so nothing
# is hardcoded from memory. Skips the trailing `primary key (...)` line.
col_index() {
    awk -v t="$1" -v c="$2" '
        $1=="create" && $2=="table" && $3==t { intab=1; n=0; next }
        intab && /^\)/ { exit }
        intab && $1=="primary" { next }
        intab && $1 ~ /^[a-z_0-9]+$/ { n++; if ($1==c) { print n; exit } }
    ' "${TPCDS_TOOLS}/tpcds.sql"
}

# ---------------------------------------------------------------- build-data
cmd_build_data() {
    guard_sf1_sweep
    [[ -d "${SRC_DATA_DIR}" ]] || die "SF=1 TSVs missing — run scripts/tpcds-setup.sh first"
    [[ -f "${TPCDS_TOOLS}/tpcds.sql" ]] || die "tpcds.sql missing — run scripts/tpcds-setup.sh first"
    mkdir -p "${SF025_DATA_DIR}"
    log "Sampling SF=1 TSVs -> ${SF025_DATA_DIR} (facts: key%4==0, dims: full copy)"
    local t src dst key idx in_rows out_rows
    for t in ${TABLES}; do
        src="${SRC_DATA_DIR}/${t}.tsv"
        dst="${SF025_DATA_DIR}/${t}.tsv"
        [[ -f "$src" ]] || { log "  ${t}: MISSING source tsv"; continue; }
        key=$(sample_key "$t")
        if [[ -z "$key" ]]; then
            cp -f "$src" "$dst"
            printf "  %-24s full copy (%s rows)\n" "$t" "$(wc -l < "$dst")"
        else
            idx=$(col_index "$t" "$key")
            [[ -n "$idx" ]] || die "column ${key} not found in ${t} (tpcds.sql parse failed)"
            awk -F'\t' -v c="$idx" '($c + 0) % 4 == 0' "$src" > "$dst"
            in_rows=$(wc -l < "$src"); out_rows=$(wc -l < "$dst")
            [[ "$out_rows" -gt 0 ]] || die "${t}: sampling produced 0 rows (key=${key} idx=${idx})"
            printf "  %-24s %s -> %s rows (%s%%, key=%s col %s)\n" \
                "$t" "$in_rows" "$out_rows" "$(( out_rows * 100 / in_rows ))" "$key" "$idx"
        fi
    done
    log "build-data done"
}

# ------------------------------------------------------------------ load-pg
cmd_load_pg() {
    guard_sf1_sweep
    [[ -d "${SF025_DATA_DIR}" ]] || die "run build-data first"
    log "Recreating PG database ${SF025_PG_DB} on :${TPCDS_PG_PORT}"
    ${PG_ADMIN} -c "DROP DATABASE IF EXISTS ${SF025_PG_DB}" >/dev/null
    ${PG_ADMIN} -c "CREATE DATABASE ${SF025_PG_DB}" >/dev/null
    ${PG_PSQL} -q -f "${TPCDS_TOOLS}/tpcds.sql" 2>&1 | tail -2 || true
    local t cnt
    for t in ${TABLES}; do
        printf "  %-24s " "$t"
        if ${PG_PSQL} -v ON_ERROR_STOP=1 -c "COPY ${t} FROM '${SF025_DATA_DIR}/${t}.tsv'" >/dev/null; then
            cnt=$(${PG_PSQL} -t -A -c "SELECT count(*) FROM ${t}")
            echo "OK (${cnt} rows)"
        else
            echo "COPY FAILED"
        fi
    done
    log "ANALYZE (PG keeps stats persistently — one-time)"
    ${PG_PSQL} -c "ANALYZE" >/dev/null
    log "load-pg done"
}

# ------------------------------------------------------------ binary identity
#
# Why this exists (2026-07-30). The sweep report stamped `# goopg: $(git log
# --oneline -1)` — the WORKING TREE's HEAD — while `cmd_load_goopg` accepted any
# already-present binary (`[[ -x "${GOOPG_BIN}" ]] || go build`). Those two
# facts together let a report claim a commit it never executed: GOOPG_BIN is one
# shared path (tmp/goopg-bench-bin) that the nightly CI batch and every TPC-H
# bench script also build into, so the file sitting there belongs to whoever
# built it last. Since every M0125 acceptance is a row-count/checksum verdict
# read off these reports, "which binary produced this" is load-bearing evidence,
# not decoration.
#
# So: build unconditionally from the current tree (the Go build cache makes that
# ~1 s when nothing changed), and stamp what actually ran. SF025_NO_BUILD=1 keeps
# a deliberately-foreign binary (a bisect probe) usable, at the cost of the
# report saying so out loud.
sf025_bin_provenance=""          # set by sf025_ensure_bin; echoed into the report
sf025_engine_id_at_start=""      # D4a comparability key, captured before the build
sf025_bin_sha_at_start=""        # on-disk image the sweep intended to measure
sf025_report=""                  # cmd_sweep's report path (the restart guard appends)
sf025_sweep_active=0             # 1 once the sweep loop owns the server
sf025_plan_pin_failed=0          # 1 when SF025_PLAN_PIN=1 and the plan channel moved
sf025_counts_final=0             # 1 once cmd_sweep has its final verdict counters
sf025_final_bad=0                # MISMATCH+CKMISMATCH+ERROR of the finished sweep
sf025_final_timeouts=0           # TIMEOUT count of the finished sweep
sf025_nli_census="${GOOPG_NLI_CENSUS:-0}"          # preserve an explicit caller trace request
sf025_dp_trace="${GOOPG_PGSHAPED_DP_TRACE:-0}"     # preserve an explicit caller trace request

sf025_ensure_bin() {
    local tree_sha dirty built="rebuilt from tree"
    tree_sha=$(cd "${REPO_ROOT}" && git rev-parse --short HEAD 2>/dev/null || echo unknown)
    # "Dirty" must mean "the binary is not HEAD's code": only tracked Go sources
    # and the module files can change what got compiled. Untracked analysis
    # artefacts and .ralph churn are always present in a loop's tree and would
    # make the flag fire on every run, i.e. mean nothing.
    dirty=$(cd "${REPO_ROOT}" && git status --porcelain --untracked-files=no \
                -- '*.go' go.mod go.sum 2>/dev/null | head -1)
    if [[ "${SF025_NO_BUILD:-0}" == "1" ]]; then
        [[ -x "${GOOPG_BIN}" ]] || die "SF025_NO_BUILD=1 but ${GOOPG_BIN} is not executable"
        built="PRE-EXISTING, NOT BUILT BY THIS RUN (SF025_NO_BUILD=1) — provenance unknown"
        [[ -z "${GOOPG_TEST_BINARY:-}" ]] || built="GIVEN BINARY ${GOOPG_BIN} (GOOPG_TEST_BINARY) — not built by this run"
    else
        # Refuse to clobber the SHARED default while a foreign bench harness owns
        # the host: the nightly runs servers from this exact file for hours and
        # restarts them between stages, so overwriting it mid-run would swap the
        # binary under someone else's measurement. FORCE=1 does NOT waive this —
        # it waives timing contamination, which is a different question.
        if [[ "${GOOPG_BIN}" == "${REPO_ROOT}/tmp/goopg-bench-bin" ]] \
           && grep -qE 'ci/batch/(run-nightly\.sh|stages/)|[b]ash scripts/tpcds-bench-compare\.sh' \
                   <<<"$(bench_foreign_procs)"; then
            die "refusing to rebuild the SHARED ${GOOPG_BIN} while the nightly/SF=1 harness runs from it; re-run with GOOPG_BIN=${REPO_ROOT}/tmp/goopg-sf025-bin"
        fi
        mkdir -p "$(dirname "${GOOPG_BIN}")"
        log "building goopg -> ${GOOPG_BIN} (tree ${tree_sha}${dirty:+, dirty})"
        ( cd "${REPO_ROOT}" && go build -o "${GOOPG_BIN}" ./cmd/goopg ) \
            || die "goopg build failed"
    fi
    # Field names and semantics are D4a's, verbatim, so an SF0.25 header and an
    # SF=1 header can be compared line for line (helpers in env_tpcds.sh).
    # `running=` is filled in later — the postmaster does not exist yet here.
    sf025_engine_id_at_start=$(bench_engine_id)
    sf025_bin_provenance=$(printf '# goopg: %s\n# engine-id: %s\n# build: %s%s' \
        "$(cd "${REPO_ROOT}" && git log --oneline -1 2>/dev/null)" \
        "${sf025_engine_id_at_start}" \
        "${built}" \
        "${dirty:+ [tree DIRTY in Go sources — the binary is not this commit alone]}")
}

# sf025_engine_binary_line — D4a's third field, emitted once the cluster is up.
# on-disk vs running differ whenever a foreign harness rebuilt the shared path
# after this server started; the sweep header must show which image answered.
sf025_engine_binary_line() {
    local running ondisk
    running=$(bench_running_engine_sha "${SF025_GOOPG_DATA}")
    ondisk=$(bench_engine_bin_sha "${GOOPG_BIN}")
    printf '# engine-binary: running=%s on-disk=%s (%s)\n' "${running}" "${ondisk}" "${GOOPG_BIN}"
    [[ "${running}" != "${ondisk}" ]] && \
        printf '# WARNING: the serving goopg is not the on-disk build of %s — a foreign harness rebuilt it; this run measures the `running` image.\n' "${GOOPG_BIN}"
    return 0
}

# --------------------------------------------------------------- goopg server
sf025_goopg_stop() {
    "${GOOPG_BIN}" stop -D "${SF025_GOOPG_DATA}" >/dev/null 2>&1 || true
    systemctl --user stop "${CG_UNIT}.scope" >/dev/null 2>&1 || true
    systemctl --user reset-failed "${CG_UNIT}.scope" >/dev/null 2>&1 || true
}

sf025_goopg_start() {
    sf025_goopg_stop
    local hba_arg=()
    [[ -f "${SF025_GOOPG_DATA}/pg_hba.conf" ]] && hba_arg=(--hba "${SF025_GOOPG_DATA}/pg_hba.conf")
    GOOPG_NLI_CENSUS="${sf025_nli_census}" \
    GOOPG_PGSHAPED_DP_TRACE="${sf025_dp_trace}" \
    GOOPG_CG_UNIT="${CG_UNIT}" "${REPO_ROOT}/scripts/goopg-test-run.sh" \
        "${GOOPG_BIN}" start -D "${SF025_GOOPG_DATA}" \
        --listen "127.0.0.1:${SF025_PORT}" "${hba_arg[@]}" \
        >> "${SF025_LOG}" 2>&1 &
    local i
    for i in $(seq 1 180); do
        if pg_isready -h 127.0.0.1 -p "${SF025_PORT}" -U "${PG_SUPERUSER}" >/dev/null 2>&1; then
            sf025_guard_engine_stable
            return 0
        fi
        sleep 1
    done
    die "goopg (sf025) did not become ready in 180s — see ${SF025_LOG}"
}

# sf025_guard_engine_stable — every RESTART_AFTER_TIMEOUT bounce and every
# crash-restart re-execs ${GOOPG_BIN} as it is *then*, so a foreign harness that
# rebuilt the shared path mid-sweep silently swaps the engine under the report
# (D4a's second failure direction). Mirror the SF=1 harness's policy: a changed
# engine-id VOIDS the run and must be shouted in the artefact, not left to
# process archaeology; a changed image with identical source is a docs/tracker
# commit rebuild and voids nothing.
sf025_guard_engine_stable() {
    [[ "${sf025_sweep_active}" == "1" ]] || return 0
    local now_id now_sha msg=""
    now_id=$(bench_engine_id)
    now_sha=$(bench_engine_bin_sha "${GOOPG_BIN}")
    if [[ "${now_id}" != "${sf025_engine_id_at_start}" ]]; then
        msg="      *** SWEEP VOID: engine source changed mid-sweep (engine-id ${sf025_engine_id_at_start} -> ${now_id}); verdicts before and after this restart are not one measurement ***"
    elif [[ "${now_sha}" != "${sf025_bin_sha_at_start}" && -n "${GOOPG_TEST_BINARY:-}" ]]; then
        msg="      *** SWEEP VOID: the given binary ${GOOPG_BIN} changed mid-sweep (${sf025_bin_sha_at_start} -> ${now_sha}) ***"
    elif [[ "${now_sha}" != "${sf025_bin_sha_at_start}" ]]; then
        msg="      (engine source unchanged; ${GOOPG_BIN} image re-built ${sf025_bin_sha_at_start} -> ${now_sha} — docs/tracker commit, not a code change)"
    fi
    if [[ -n "${msg}" ]]; then
        echo "${msg}"
        [[ -n "${sf025_report}" ]] && echo "${msg}" >> "${sf025_report}"
    fi
    return 0
}

# --------------------------------------------------------------- load-goopg
cmd_load_goopg() {
    guard_sf1_sweep
    [[ -d "${SF025_DATA_DIR}" ]] || die "run build-data first"
    sf025_ensure_bin
    log "Initialising fresh goopg cluster at ${SF025_GOOPG_DATA} (port ${SF025_PORT})"
    sf025_goopg_stop
    rm -rf "${SF025_GOOPG_DATA}"
    "${GOOPG_BIN}" init --locale=C -D "${SF025_GOOPG_DATA}" >/dev/null
    # Measurement convention (2026-09-24): every measurement cluster carries
    # work_mem explicitly in its own postgresql.conf. `goopg init` writes
    # PG's all-commented template, so the line is added here — as
    # bench/tpch/setup_goopg.sh does — rather than relying on the BootVal.
    echo "work_mem = 512MB" >> "${SF025_GOOPG_DATA}/postgresql.conf"
    sf025_goopg_start
    log "Loading schema + data"
    ${GOOPG_PSQL} -q -f "${TPCDS_TOOLS}/tpcds.sql" 2>&1 | tail -2 || true
    local t cnt
    for t in ${TABLES}; do
        printf "  %-24s " "$t"
        if ${GOOPG_PSQL} -c "COPY ${t} FROM '${SF025_DATA_DIR}/${t}.tsv'" >/dev/null 2>&1; then
            cnt=$(${GOOPG_PSQL} -t -A -c "SELECT count(*) FROM ${t}" 2>/dev/null)
            echo "OK (${cnt} rows)"
        else
            echo "COPY FAILED"
        fi
    done
    # Owner decision 2026-10-19 (M0146-0215/-0216): the shipped corpus carries
    # the PG reference's own statistics, imported with PG 18's
    # pg_restore_*_stats into never-analyzed tables (as pg_restore does), so
    # the census measures planner logic rather than ANALYZE sample variance
    # (PG seeds its sampler per process; no port reproduces its sample).
    # VACUUM first truncates COPY's bulk-extension heap tail, as the
    # reference's autovacuum did. Importing over a goopg ANALYZE would MERGE
    # and leave goopg slots PG lacks, so there is no ANALYZE here. The
    # reference unreachable -> fall back to goopg's own ANALYZE, loudly.
    log "VACUUM + PG statistics import + CHECKPOINT"
    local t ok=0
    for t in ${TABLES}; do
        ${GOOPG_PSQL} -c "VACUUM ${t}" >/dev/null 2>&1 || true
    done
    mkdir -p "${SF025_RESULTS_DIR}"
    local stats="${SF025_RESULTS_DIR}/.pg-stats-import.sql"
    if pg_dump --statistics-only -h "${TPCDS_HOST}" -p "${TPCDS_PG_PORT}" -U "${TPCDS_PG_USER}" \
            -d "${SF025_PG_DB}" -f "${stats}" 2>/dev/null; then
        local res
        res=$(${GOOPG_PSQL} -X -q -At -f "${stats}" 2>&1)
        log "  stats import: $(grep -c '^t$' <<<"${res}") true, $(grep -c '^f$' <<<"${res}") false, $(grep -c 'ERROR' <<<"${res}") ERROR"
        rm -f "${stats}"
    else
        log "  WARNING: cannot pg_dump --statistics-only from :${TPCDS_PG_PORT}/${SF025_PG_DB} — falling back to goopg ANALYZE (NOT the shipped-corpus convention)"
        for t in ${TABLES}; do
            ${GOOPG_PSQL} -c "ANALYZE ${t}" >/dev/null 2>&1 || true
        done
    fi
    for t in ${TABLES}; do
        if ${GOOPG_PSQL} -t -A -c "SELECT reltuples FROM pg_class WHERE relname = '${t}' AND reltuples > 0" 2>/dev/null | grep -q .; then
            ok=$((ok + 1))
        fi
    done
    log "  reltuples verification: ${ok}/25 tables have reltuples > 0"
    ${GOOPG_PSQL} -c "CHECKPOINT" >/dev/null 2>&1 || true
    sf025_goopg_stop
    log "load-goopg done (server stopped; the sweep starts its own fresh instance)"
}

# ------------------------------------------------------------------- oracle
# Reap PG backends left running after a client-side timeout. The victim set
# MUST be materialised before pg_terminate_backend: SQL does not guarantee
# WHERE evaluation order, and the naive single-WHERE form killed a healthy
# backend (PG Q6) on 2026-07-27.
reap_pg_orphans() {
    ${PG_ADMIN} -t -A -c "
        with victims as materialized (
            select pid from pg_stat_activity
            where backend_type='client backend'
              and pid <> pg_backend_pid()
              and datname='${SF025_PG_DB}'
              and state='active'
              and now()-query_start > interval '${ORACLE_TIMEOUT} seconds'
        )
        select count(*) from victims where pg_terminate_backend(pid)" 2>/dev/null || true
}

# query_limits — the LIMIT values written in a query file, comma-joined.
#
# Feeds the checksum tool's saturation rule (design 0124-0005 D3): a result
# block holding exactly as many rows as a LIMIT allows had rows discarded at the
# window boundary, so its row SET is only stable if the ORDER BY is a total
# order — which we cannot prove per query. Those report ck=n/a and stay
# row-count-only rather than risk a spurious CKMISMATCH on a legitimate tie.
query_limits() {
    grep -oiE 'limit +[0-9]+' "$1" 2>/dev/null \
        | grep -oE '[0-9]+' | sort -un | paste -sd, - || true
}

# result_rows_ck — "<rows> <ck>" for one psql result capture, both derived from
# the SAME parse of the SAME run. A checksum captured in a different run than
# its row count is not a fixture, it is two fixtures (design D1).
result_rows_ck() {
    local out
    out=$("${CKSUM}" "$1" --limits "$(query_limits "$2")" 2>/dev/null) || {
        echo "0 err"; return 0
    }
    echo "$(sed -n 's/.*rows=\([0-9]*\).*/\1/p' <<<"$out") $(sed -n 's/.*ck=\([^ ]*\).*/\1/p' <<<"$out")"
}

# The query files are generated, gitignored data (tpcds-setup.sh). A tree
# generated before M0146-0140 still holds Q36/Q70/Q86 with `limit 100;`
# inside the subquery wrapper, which no engine parses, while the oracle now
# carries real rows for them. The helper is idempotent, so repairing them
# in place here keeps an older checkout's sweep comparable.
ensure_query_fixes() {
    python3 -I "${SCRIPT_DIR}/tpcds_fix_loch_queries.py" \
        "${QDIR}/query36.sql" "${QDIR}/query70.sql" "${QDIR}/query86.sql" >/dev/null \
        || die "cannot repair Q36/Q70/Q86 under ${QDIR} (scripts/tpcds_fix_loch_queries.py)"
}

cmd_oracle() {
    guard_sf1_sweep
    ensure_query_fixes
    # cmd_oracle TRUNCATES the fixture. A partial re-capture under QUERIES would
    # therefore delete the other 98 rows, silently turning the gate into a
    # 1-query no-op — so a subset capture must name its own output file.
    if [[ -n "${QUERIES:-}" && -z "${SF025_ORACLE:-}" ]]; then
        die "QUERIES= with 'oracle' would truncate the git-tracked fixture; set SF025_ORACLE=<scratch path> too"
    fi
    mkdir -p "${OUTDIR}"
    # PLAIN execution, not EXPLAIN ANALYZE (M0124-0005 / design D1). EXPLAIN
    # ANALYZE emits a plan and NO result tuples, so there is nothing to
    # checksum in that run — and rows and ck must come from the SAME run or the
    # fixture is two fixtures. The switch also changes how `rows` is derived
    # (result tuples, not top-node `actual rows=`), which is why D5 makes
    # "re-captured counts equal the pinned ones, query for query" the
    # load-bearing acceptance criterion.
    log "Capturing PG oracle (plain run + value checksum, timeout ${ORACLE_TIMEOUT}s/query) -> ${ORACLE}"
    {
        echo "# TPC-DS SF0.25 row-count + value-checksum oracle — PostgreSQL 18.3 ground truth"
        echo "# captured: $(date -Iseconds)  source: $(git -C "${REPO_ROOT}" log --oneline -1 | cut -d' ' -f1)"
        echo "# dataset: SF=1 TSVs, facts quartered by key parity (see tpcds-sf025-regression.sh header)"
        echo "# format: q|status|rows|ck|secs   (secs are machine-specific; rows and ck are the fixture)"
        echo "# ck: scripts/tpcds-result-checksum.py — sha256/16 over field-stripped rows,"
        echo "#     fractional numerics canonicalised to 12 significant digits (goopg's"
        echo "#     stddev_samp differs from PG's sqrt_var in the last 1-2 digits: ledger row"
        echo "#     'tpcds-round2 stddev-precision'). Column NAMES are excluded. Rows are NOT"
        echo "#     sorted, so a wrong ORDER BY is a checksum failure, not a silent pass."
        echo "# ck=n/a: a LIMIT window saturated at its bound — the row SET is ambiguous at"
        echo "#     the boundary tie group, so the query stays row-count-only (design D3)."
        echo "# This file is GIT-TRACKED as a pinned fixture so other machines/CI can skip"
        echo "# the ~3 min PG capture. Re-run 'oracle' only when the dataset or queries change."
    } > "${ORACLE}"
    local q qf res secs start rc rows ck status zero=0 okc=0 ckc=0 nac=0
    for q in $(query_list); do
        if grep -qw "$q" <<<"${PG_SKIP}"; then
            echo "${q}|SKIP_QUERYGEN|0|n/a|0" >> "${ORACLE}"
            printf "Q%-3s SKIP (dsqgen artefact)\n" "$q"
            continue
        fi
        qf="${QDIR}/query${q}.sql"
        [[ -f "$qf" ]] || { echo "${q}|MISSING|0|n/a|0" >> "${ORACLE}"; continue; }
        res="${OUTDIR}/pg_q${q}_result.txt"
        # Millisecond resolution (take2 P0-09). bash's SECONDS is integer, so
        # 54 of the 95 OK rows in the committed fixture read `0` and the column
        # said nothing. EPOCHREALTIME is bash 5 and costs no subprocess.
        # NOTE: `secs` is informational — the fixture is `rows` and `ck` (see
        # this file's oracle header) — so this does NOT justify a re-capture on
        # its own; the resolution lands on the next capture required for another
        # reason, under design D5.
        start=${EPOCHREALTIME/./}
        timeout "${ORACLE_TIMEOUT}" ${PG_PSQL} -f "$qf" > "$res" 2>&1 && rc=0 || rc=$?
        secs=$(awk -v us=$(( ${EPOCHREALTIME/./} - start )) 'BEGIN{printf "%.3f", us/1000000}')
        ck="n/a"
        if [[ $rc -eq 124 ]]; then
            status="TIMEOUT"; rows=0
            reap_pg_orphans >/dev/null
        elif grep -qE '^(psql:[^ ]*:[0-9]+: )?(ERROR|FATAL|PANIC):' "$res"; then
            status="PG_ERROR"; rows=0
        elif [[ $rc -ne 0 ]]; then
            # M0125-0027 sibling: a psql that never connected exits non-zero
            # with no ERROR:/FATAL: prefix — it must not be captured as an OK
            # oracle cell with the error text's "row count". Only rc==0 is OK.
            status="PG_NOCONN"; rows=0
        elif grep -qw "$q" <<<"${ENGINE_GAP}"; then
            status="SKIP_ENGINE_GAP"; read -r rows ck < <(result_rows_ck "$res" "$qf")
        else
            status="OK"; read -r rows ck < <(result_rows_ck "$res" "$qf")
            okc=$((okc+1)); [[ "$rows" == "0" ]] && zero=$((zero+1))
            if [[ "$ck" == "n/a" ]]; then nac=$((nac+1)); else ckc=$((ckc+1)); fi
        fi
        echo "${q}|${status}|${rows}|${ck}|${secs}" >> "${ORACLE}"
        printf "Q%-3s %-9s %6ss %8s rows  ck=%s\n" "$q" "$status" "$secs" "$rows" "$ck"
    done
    log "oracle done: ${okc} queries captured (${ckc} with a checksum, ${nac} ck=n/a); ${zero} return 0 rows"
    [[ "$zero" -gt 0 ]] && log "NOTE: 0-row oracles give a weak regression signal (0==0 passes trivially)"
    true
}

# -------------------------------------------------------------- plan channel
#
# Why the gate needs one (M0127-P5.6-g-i-b, 2026-08-05). The row-count +
# checksum verdict above is the PRIMARY bar and is not weakened by anything in
# this section — nothing here can fail the gate. But it is blind to plan shape,
# and P5.6-g-i measured how blind: commit `4b820ab8` re-ordered **74 of 99**
# TPC-DS plans while the sweep reported a verdict identical to the previous
# baseline line for line (PASS=94, the same 57 checksums, the same single Q47
# TIMEOUT). For a milestone whose whole subject is the join search, 74 plans
# moving in silence is the event we most want the artefact to record.
#
# A-05 promotion: SF025_PLAN_PIN=1 makes this channel BLOCKING — movement vs
# an explicit SF025_PLANS_BASELINE fails the sweep (--strict) — so this file
# is now also the TPC-DS plan pin. No second channel was built: same capture,
# same diff tool, same baseline mechanism; see SF025_PLAN_PIN in the Env block
# above and sf025_plan_channel below.
#
# The channel is EXPLAIN-without-ANALYZE, so it executes nothing: no timings and
# no actual rows enter the file, which is what makes the capture byte-stable.
# P5.6-g-i measured that noise floor directly — the same binary captured twice
# produced byte-identical plans for all 99 queries — so a diff here is signal.
#
# Every statement in a query file is EXPLAIN-prefixed (Q14/23/24/39 hold two),
# so the second statement of those four is never executed either. The file
# format is deliberately identical to the hand-rolled capture that preceded this
# (`analysis/leftdeep-joins/2026-08-05-p56gi-capture.sh`), so the four committed
# corpus captures from that loop remain valid baselines for
# `scripts/tpcds-plan-diff.py`.
PLAN_TIMEOUT="${PLAN_TIMEOUT:-180}"
PLAN_DIFF="${PLAN_DIFF:-${SCRIPT_DIR}/tpcds-plan-diff.py}"

# ------------------------------------------------------------ status channel
#
# Why the gate needs this one too (M0127-P5.6-f-v, 2026-08-05). The SUMMARY line
# is a set of COUNTS, and `TIMEOUT=1` is invariant to WHICH query timed out. On
# 2026-08-04/05 commit `ce027cee` traded Q72's timeout for Q47's (31 s -> 523 s)
# and the summary was byte-identical across FOUR sweeps; it took a bisect
# against a copy of the cluster to find (analysis/m0127-p56fiii/README.md,
# design 09 §5.15). The plan channel above would not have caught it either: it
# reports that a shape moved, not that a query stopped finishing.
#
# So the sweep also diffs its own per-query STATUS/RUNTIME VECTOR against the
# previous report and prints what moved BY NAME (`TIMEOUT +Q47 -Q72`). Input is
# the report itself, so no new artefact is produced and every archived report is
# a valid baseline. Non-blocking, exactly like the plan channel: performance
# never fails this gate, only correctness does.
SWEEP_DIFF="${SWEEP_DIFF:-${SCRIPT_DIR}/tpcds-sweep-diff.py}"

# sf025_sweep_baseline — the report this run is diffed against, chosen BEFORE the
# new one is created so it can never select itself (same rule, and the same
# hazard, as sf025_plan_baseline). Unlike the plan baseline it skips SUBSET
# PROBES: a probe covers a handful of queries and is stamped "NOT a gate
# result", so diffing a full sweep against one would compare 3 queries and stay
# silent about the other 96. The newest FULL report is the last comparable gate
# run. SF025_SWEEP_BASELINE overrides it; `none` suppresses.
sf025_sweep_baseline() {
    if [[ -n "${SF025_SWEEP_BASELINE:-}" ]]; then
        [[ "${SF025_SWEEP_BASELINE}" == "none" ]] || echo "${SF025_SWEEP_BASELINE}"
        return 0
    fi
    local f
    for f in $(ls -t "${OUTDIR}"/sweep-*.txt 2>/dev/null); do
        grep -q '^# SUBSET PROBE' "$f" || { echo "$f"; return 0; }
    done
    # Only probes exist (or nothing does): fall back to the newest, whatever it
    # is — the diff itself labels a probe baseline out loud.
    ls -t "${OUTDIR}"/sweep-*.txt 2>/dev/null | head -1 || true
}

# sf025_status_delta_channel <report> <baseline> — append the named delta to the
# report. Swallows every failure: a broken delta must not turn a passing
# correctness gate red.
sf025_status_delta_channel() {
    local report="$1" baseline="$2"
    {
        echo ""
        if [[ -n "${baseline}" && -f "${baseline}" ]]; then
            python3 "${SWEEP_DIFF}" "${baseline}" "${report}" 2>&1 || true
        else
            echo "# status-delta: no previous sweep report to diff against (first run, or SF025_SWEEP_BASELINE=none)"
        fi
        echo "# The status-delta channel is NON-BLOCKING: it never changes this gate's exit status."
    } | tee -a "${report}"
}

# sf025_planner_flags_line — the arm label, shared by the sweep report and the
# plan capture. D4a made the report say which ENGINE ran; a planner A/B
# additionally needs it to say which FLAGS ran, or two arms of the same commit
# produce artefacts that are indistinguishable on their face and the comparison
# rests on the operator's memory of what was exported. Every flag is printed
# even when unset, so "off" is a positive statement in the file rather than the
# absence of a line.
#
# RELSIZE's unset label says `unset(2)`, not `unset(off)`, from 2026-07-30:
# M0125-0005 flipped defaultRelSizeFallbackStage to 2 and `=0` became the
# explicit opt-out. The old label survived the flip and made every artefact
# captured after it state the OPPOSITE of the regime it measured — the same
# defect class M0125-0011 fixed when the report could still name a binary it had
# never run.
#
# A plan diff between two captures taken under different flags is meaningless,
# which is why the capture stamps this too and not just the sweep.
#
# GOOPG_PGSHAPED_DP/_COLLAPSE joined the line at M0127-P5.9 run 3, when this
# gate was first used as an ARM of a planner A/B (09 §3 clause 4). Without them
# a flag-ON sweep is byte-indistinguishable from a flag-OFF one — precisely the
# failure this function exists to prevent, one flag generation later.
#
# M0127-P5.9-n (2026-08-06) then walked straight into the RELSIZE defect the
# paragraph above describes, one flag generation later still. The DP flip
# (`b92582fb`) made `GOOPG_PGSHAPED_DP` default-ON with `=0` as the opt-out, and
# the `unset(off)` label survived it — so every artefact captured between the
# flip and this fix (`sweep-20260806-022814.txt`, `plans-20260806-022814.txt`)
# states the OPPOSITE of the regime it measured. The label is now `unset(on)`.
# Same commit retired `GOOPG_COST_DRIVEN_JOINORDER` entirely: no code reads it
# any more (`internal/planner/bushy.go:13`), so printing it as a live flag
# invited a later loop to A/B a variable the binary cannot see. It is stamped
# `retired` rather than dropped, because dropping it would make old artefacts
# that DO carry it look like they were captured by this version of the gate.
#
# M0127-P5.9-q (2026-08-06) took the labels away from this printf. Fixing the
# same defect by hand for the second time is evidence that hand-written labels
# do not survive a flip, so the list and its unset-labels now come from
# `scripts/planner-flags.env`, GENERATED from the Go defaults
# (internal/planner/flaglabels.go) and guarded by a unit test. Adding a
# plan-shaping flag in Go now stamps it here with no edit to this file — which
# is how the six flags this function never named (EXISTS_TO_ANY, UNNEST_PREDP,
# INDEXKEY_HARVEST, NLI_COSTGATE, HASH_OUTER_JOIN, MHJ_PACKING_OFF) joined the
# line in the same commit.
sf025_planner_flags_line() {
    printf '# planner-flags: %s\n' "$(planner_flags_body)"
}

# sf025_plan_baseline — the capture this run is diffed against: the newest
# plans-*.txt already in the results dir, chosen BEFORE the new file is created
# so it can never select itself. SF025_PLANS_BASELINE overrides it (point it at
# one of the committed corpus captures to attribute a change to a specific
# commit); `none` suppresses the diff for a first capture on a fresh dir.
sf025_plan_baseline() {
    if [[ -n "${SF025_PLANS_BASELINE:-}" ]]; then
        [[ "${SF025_PLANS_BASELINE}" == "none" ]] || echo "${SF025_PLANS_BASELINE}"
        return 0
    fi
    ls -t "${OUTDIR}"/plans-*.txt 2>/dev/null | head -1 || true
}

# sf025_capture_plans <outfile> — one EXPLAIN pass over the corpus on the
# server that is currently up. The caller owns the server's lifecycle: the
# capture must run on a FRESHLY started instance so a sweep's accumulated heap
# (and any RESTART_AFTER_TIMEOUT bounce it took) cannot be confused for a
# planner input.
#
# The capture is ALWAYS the full 1..99 corpus, even under QUERIES= — unlike the
# sweep, which a subset turns into a probe. A plan file's whole purpose is to be
# diffable against every other plan file, and a subset capture would report the
# other 98 queries as `removed` against any real baseline. At 14 s for the full
# corpus there is nothing to save by narrowing it.
sf025_capture_plans() {
    local out="$1" q f rc
    [[ -n "${QUERIES:-}" ]] && log "  (plan capture ignores QUERIES= — it is always the full corpus)"
    {
        echo "# TPC-DS SF0.25 plan-shape capture — $(date -Iseconds)"
        echo "${sf025_bin_provenance}"
        sf025_planner_flags_line
        echo "# EXPLAIN only (no ANALYZE): nothing in this file was executed."
        echo "# diff with: scripts/tpcds-plan-diff.py OLD NEW [--verbose]"
    } > "${out}"
    for q in $(seq 1 99); do
        f="${QDIR}/query${q}.sql"
        [[ -f "$f" ]] || continue
        echo "===== Q${q} =====" >> "${out}"
        python3 - "$f" > "${OUTDIR}/.explain_all.sql" <<'PY'
import sys
src = open(sys.argv[1]).read()
for stmt in src.split(';'):
    if stmt.strip():
        print("EXPLAIN " + stmt.strip() + ";")
PY
        timeout "${PLAN_TIMEOUT}" ${GOOPG_PSQL} -f "${OUTDIR}/.explain_all.sql" >> "${out}" 2>&1 \
            || { rc=$?; echo "(explain rc=${rc})" >> "${out}"; }
    done
    rm -f "${OUTDIR}/.explain_all.sql"
}

# cmd_plans — the channel on its own, without the ~1 h sweep in front of it.
# A plan-only pass is ~20 s (14 s of EXPLAIN plus the server bounce), which is
# what makes "did this commit move any plan?" a question a loop can afford to
# ask before it asks the expensive one.
cmd_plans() {
    guard_sf1_sweep
    [[ -d "${SF025_GOOPG_DATA}" ]] || die "run load-goopg first"
    mkdir -p "${OUTDIR}"
    sf025_ensure_bin
    sf025_bin_sha_at_start=$(bench_engine_bin_sha "${GOOPG_BIN}")
    local baseline plans
    baseline=$(sf025_plan_baseline)
    plans="${OUTDIR}/plans-$(date +%Y%m%d-%H%M%S).txt"
    log "plan-shape capture (EXPLAIN only, timeout ${PLAN_TIMEOUT}s/query) -> ${plans}"
    sf025_goopg_start
    sf025_capture_plans "${plans}"
    sf025_goopg_stop
    if [[ -n "${baseline}" && -f "${baseline}" ]]; then
        if [[ "${SF025_PLAN_PIN:-0}" == "1" ]]; then
            python3 "${PLAN_DIFF}" "${baseline}" "${plans}" --strict
        else
            python3 "${PLAN_DIFF}" "${baseline}" "${plans}"
        fi
    elif [[ "${SF025_PLAN_PIN:-0}" == "1" && "${SF025_PLANS_BASELINE:-}" != "none" ]]; then
        die "plan pin (SF025_PLAN_PIN=1) has no baseline to diff against — set SF025_PLANS_BASELINE=<blessed capture> (or =none to bless this capture explicitly)"
    else
        log "no baseline capture to diff against (first run, or SF025_PLANS_BASELINE=none)"
    fi
    log "plans: ${plans}"
}

# sf025_plan_channel <report> — the sweep's tail. Restarts the server so the
# capture is S-cold like the sweep itself, captures, diffs, and appends the
# result to the sweep report. Runs in a subshell and swallows every failure:
# a broken plan pass must not turn a passing correctness gate red — UNLESS
# SF025_PLAN_PIN=1 (A-05 TPC-DS plan pin), which promotes the channel to a
# blocking gate via --strict (movement fails the sweep) and requires an
# explicit SF025_PLANS_BASELINE (unset baseline under the pin is itself a
# FAIL; =none is the explicit one-run suppression).
sf025_plan_channel() {
    local report="$1" baseline plans trace trend old_nli old_dp rc=0 diff_rc=0 flow_rc=0 pinned=0 log_bytes=0
    [[ "${SF025_PLAN_PIN:-0}" == "1" ]] && pinned=1
    baseline=$(sf025_plan_baseline)
    plans="${report%/*}/plans-${report##*/sweep-}"
    trace="${plans%.txt}.flow.log"
    trend="${report%/*}/flow-convergence.tsv"
    # Byte offset, NOT `wc -l`: on the multi-GB shared log a line count is an
    # O(log) full read (~50 min at 159 GB). stat is O(1), and tail -c streams
    # from the recorded EOF so extraction cost scales with what was APPENDED.
    log_bytes=$(stat -c %s "${SF025_LOG}" 2>/dev/null || echo 0)
    old_nli="${sf025_nli_census}"
    old_dp="${sf025_dp_trace}"
    sf025_nli_census=1
    sf025_dp_trace=1
    (
        sf025_goopg_start
        sf025_capture_plans "${plans}"
        sf025_goopg_stop
    ) >> "${SF025_LOG}" 2>&1 || rc=$?
    tail -c +$((log_bytes + 1)) "${SF025_LOG}" > "${trace}" 2>/dev/null || true
    # (The knob-arm flow lane — a second EXPLAIN pass under
    # GOOPG_JOINTREE_PIPELINE=0 as a legacy control — was deleted with the
    # legacy pipeline, M0145-0008.)
    sf025_nli_census="${old_nli}"
    sf025_dp_trace="${old_dp}"
    {
        echo ""
        if [[ "${rc}" -ne 0 ]]; then
            echo "=== PLAN-SHAPE: capture FAILED (rc=${rc}) — see ${SF025_LOG}; the verdict above is unaffected ==="
            [[ "${pinned}" == "1" ]] && diff_rc=1
        elif [[ "${pinned}" == "1" && -z "${SF025_PLANS_BASELINE:-}" ]]; then
            echo "=== PLAN-SHAPE PIN: FAIL — SF025_PLAN_PIN=1 requires an explicit SF025_PLANS_BASELINE (the default floating newest-capture baseline would auto-accept the movement it just recorded); bless with SF025_PLANS_BASELINE=none, or accept by pointing at the blessed capture ==="
            diff_rc=1
        elif [[ -n "${baseline}" && -f "${baseline}" ]]; then
            if [[ "${pinned}" == "1" ]]; then
                python3 "${PLAN_DIFF}" "${baseline}" "${plans}" --strict 2>&1 || diff_rc=$?
            else
                python3 "${PLAN_DIFF}" "${baseline}" "${plans}" 2>&1 || true
            fi
            if [[ "${pinned}" == "1" && "${diff_rc}" -ne 0 ]]; then
                echo "=== PLAN-SHAPE PIN: FAIL — plans moved vs ${baseline}; accept by blessing ${plans} as the new SF025_PLANS_BASELINE ==="
            fi
        elif [[ "${pinned}" == "1" ]]; then
            if [[ "${SF025_PLANS_BASELINE:-}" == "none" ]]; then
                echo "# plan-shape pin: explicitly suppressed for this run (SF025_PLANS_BASELINE=none) — accepted, not verified"
            else
                echo "=== PLAN-SHAPE PIN: FAIL — SF025_PLANS_BASELINE=${SF025_PLANS_BASELINE} names a missing file ==="
                diff_rc=1
            fi
        else
            echo "# plan-shape: captured ${plans} (no baseline to diff against yet)"
        fi
        if [[ "${rc}" -eq 0 ]]; then
            python3 "${SCRIPT_DIR}/flow-convergence.py" \
                --label "${report##*/}" --trend "${trend}" "${trace}" 2>&1 || flow_rc=$?
            if [[ "${flow_rc}" -ne 0 ]]; then
                echo "=== FLOW-CONVERGENCE: capture FAILED (rc=${flow_rc}) — see ${trace}; the verdict above is unaffected ==="
            fi
        fi
        if [[ "${pinned}" == "1" ]]; then
            echo "# The plan channel is BLOCKING under SF025_PLAN_PIN=1: movement above fails this gate."
        else
            echo "# The plan channel is NON-BLOCKING: it never changes this gate's exit status."
        fi
    } | tee -a "${report}"
    [[ "${diff_rc}" -ne 0 ]] && sf025_plan_pin_failed=1
    return 0
}

# -------------------------------------------------------------------- sweep
cmd_sweep() {
    guard_sf1_sweep
    ensure_query_fixes
    [[ -s "${ORACLE}" ]] || die "run oracle first"
    [[ -d "${SF025_GOOPG_DATA}" ]] || die "run load-goopg first"
    mkdir -p "${OUTDIR}"
    # Chosen BEFORE the new report exists, or the status channel would diff the
    # run against itself (sf025_plan_baseline has the same ordering constraint).
    local delta_baseline
    delta_baseline=$(sf025_sweep_baseline)
    local report="${OUTDIR}/sweep-$(date +%Y%m%d-%H%M%S).txt"
    log "goopg SF0.25 sweep (timeout ${TIMEOUT_SEC}s/query, S-cold) -> ${report}"
    sf025_ensure_bin
    sf025_bin_sha_at_start=$(bench_engine_bin_sha "${GOOPG_BIN}")
    sf025_report="$report"
    sf025_goopg_start
    # Only now is the sweep the server's owner: the guard must not fire on this
    # first, intended start.
    sf025_sweep_active=1
    local q line ostatus orows ock qf out rc secs start grows gck verdict nf
    local pass=0 mismatch=0 ckmismatch=0 gerr=0 gto=0 skip=0 ckver=0 ckna=0
    local resfile="${OUTDIR}/.goopg_result.txt"
    {
        echo "# TPC-DS SF0.25 goopg sweep — $(date -Iseconds)"
        # Identity of the engine that ACTUALLY ran, not just the tree's HEAD —
        # see sf025_ensure_bin for why the difference bit us. Same three fields as
        # the SF=1 harness (design 0124-0001 D4a).
        echo "${sf025_bin_provenance}"
        sf025_engine_binary_line
        echo "# oracle: ${ORACLE} (PG 18.3 plain-run row counts + value checksums)"
        echo "# timeout: ${TIMEOUT_SEC}s"
        # The arm label — see sf025_planner_flags_line for why a flags line is
        # load-bearing evidence and why RELSIZE's unset label reads `unset(2)`.
        # Shared with the plan capture so the two artefacts of one run agree.
        sf025_planner_flags_line
        [[ "${FORCE:-0}" == "1" ]] && \
            echo "# FORCE=1 — a foreign bench/nightly harness was running: ROW COUNTS AND CHECKSUMS ARE VALID, PER-QUERY SECONDS ARE NOT"
        [[ -n "${QUERIES:-}" ]] && \
            echo "# SUBSET PROBE (QUERIES=${QUERIES}) — NOT a gate result; the summary below covers only these queries"
    } > "$report"
    for q in $(query_list); do
        line=$(grep -E "^${q}\|" "${ORACLE}" || true)
        ostatus=$(cut -d'|' -f2 <<<"$line"); orows=$(cut -d'|' -f3 <<<"$line")
        # 4-column oracles (pre-M0124-0005: q|status|rows|secs) stay readable —
        # they simply carry no checksum, so every query is row-count-only. A
        # hard failure here would strand every checkout that has not re-captured.
        nf=$(awk -F'|' '{print NF}' <<<"$line")
        ock="n/a"; [[ "${nf:-0}" -ge 5 ]] && ock=$(cut -d'|' -f4 <<<"$line")
        if [[ "$ostatus" != "OK" ]]; then
            printf "Q%-3s SKIP (oracle: %s)\n" "$q" "${ostatus:-absent}" | tee -a "$report"
            skip=$((skip+1)); continue
        fi
        qf="${QDIR}/query${q}.sql"
        start=$SECONDS
        # Millisecond arm (EX0-06): EPOCHREALTIME costs no subprocess; the
        # integer `secs` above stays the parsed field (sweep-diff.py's
        # TIMED_RE anchors `(\d+)s\b`, which an appended `(Nms)` suffix
        # does not disturb) — ms rides alongside, additively.
        mstart=${EPOCHREALTIME/./}
        # Captured to a file rather than a shell variable so the checksum tool
        # can parse the very same bytes the verdict is drawn from. The file is
        # reused per query and only kept (under a per-query name) when the
        # verdict is bad — a passing gate must not litter the results dir.
        timeout "${TIMEOUT_SEC}" ${GOOPG_PSQL} -f "$qf" > "$resfile" 2>&1 && rc=0 || rc=$?
        secs=$((SECONDS - start))
        msecs=$(awk -v us=$(( ${EPOCHREALTIME/./} - mstart )) 'BEGIN{printf "%.0f", us/1000}')
        if [[ $rc -eq 124 ]]; then
            verdict="TIMEOUT"; gto=$((gto+1))
            printf "Q%-3s TIMEOUT  %4ss (%sms) (oracle %s rows)\n" "$q" "$secs" "$msecs" "$orows" | tee -a "$report"
            if [[ "${RESTART_AFTER_TIMEOUT:-1}" == "1" ]]; then
                echo "      (restarting goopg to drop accumulated heap)" | tee -a "$report"
                sf025_goopg_start
            fi
        elif [[ $rc -ne 0 ]] || grep -qE '^(psql:[^ ]*:[0-9]+: )?(ERROR|FATAL|PANIC):|connection to server was lost|server closed the connection' "$resfile"; then
            # rc!=0 arm added for M0125-0027: connection-refused (dead server,
            # psql exit 2) carries no ERROR: prefix and previously fell through
            # to the row-count comparison below — judging error text as rows.
            verdict="ERROR"; gerr=$((gerr+1))
            printf "Q%-3s ERROR    %4ss (%sms) %s\n" "$q" "$secs" "$msecs" \
                "$(grep -E '(ERROR|FATAL|PANIC):|connection to server' "$resfile" | head -1 | cut -c1-90)" | tee -a "$report"
            # A dead server presents as a connection error on the NEXT query;
            # probe and restart so one crash doesn't cascade.
            pg_isready -h 127.0.0.1 -p "${SF025_PORT}" -U "${PG_SUPERUSER}" >/dev/null 2>&1 || sf025_goopg_start
        else
            read -r grows gck < <(result_rows_ck "$resfile" "$qf")
            if [[ "$grows" != "$orows" ]]; then
                verdict="MISMATCH"; mismatch=$((mismatch+1))
                printf "Q%-3s MISMATCH %4ss (%sms) goopg=%s oracle=%s\n" "$q" "$secs" "$msecs" "$grows" "$orows" | tee -a "$report"
                cp -f "$resfile" "${OUTDIR}/goopg_q${q}_result.txt"
            elif [[ "$ock" != "n/a" && "$gck" != "n/a" && "$gck" != "$ock" ]]; then
                # The right number of WRONG rows — the more alarming of the two
                # failures, and the one this whole column exists to catch (Q75
                # PASSed for weeks at 100 rows over a corrupt CTE).
                verdict="CKMISMATCH"; ckmismatch=$((ckmismatch+1))
                printf "Q%-3s CKMISMATCH %2ss (%sms) %8s rows  goopg ck=%s oracle ck=%s\n" \
                    "$q" "$secs" "$msecs" "$grows" "$gck" "$ock" | tee -a "$report"
                cp -f "$resfile" "${OUTDIR}/goopg_q${q}_result.txt"
            else
                verdict="PASS"; pass=$((pass+1))
                if [[ "$ock" != "n/a" && "$gck" == "$ock" ]]; then
                    ckver=$((ckver+1))
                    printf "Q%-3s PASS     %4ss (%sms) %8s rows  ck=%s\n" "$q" "$secs" "$msecs" "$grows" "$gck" | tee -a "$report"
                else
                    ckna=$((ckna+1))
                    printf "Q%-3s PASS     %4ss (%sms) %8s rows  ck=n/a\n" "$q" "$secs" "$msecs" "$grows" | tee -a "$report"
                fi
            fi
        fi
    done
    sf025_goopg_stop
    rm -f "$resfile"
    {
        echo ""
        echo "=== SUMMARY: PASS=${pass} (${ckver} ck-verified, ${ckna} ck=n/a) MISMATCH=${mismatch} CKMISMATCH=${ckmismatch} ERROR=${gerr} TIMEOUT=${gto} SKIP=${skip} ==="
        # Say out loud how much of the PASS count is value-verified. Without
        # this, "N queries PASS" reads as "N right answers" when part of it is
        # only "N right row counts" (round-2 README §13.4 item 3).
        echo "# ck=n/a queries are row-count-only: a saturated LIMIT window has no stable row set."
    } | tee -a "$report"
    # The status-delta channel (P5.6-f-v) — the counts above cannot say WHICH
    # query owns them, so the named delta goes directly under them, before the
    # (slower) plan pass. It reads the report just written; nothing it does can
    # perturb the verdict or the exit status below.
    if [[ "${SF025_NO_DELTA:-0}" == "1" ]]; then
        echo "# status-delta: skipped (SF025_NO_DELTA=1)" | tee -a "$report"
    else
        sf025_status_delta_channel "$report" "${delta_baseline}"
    fi
    # The plan-shape channel (P5.6-g-i-b) — second, NON-BLOCKING column. It runs
    # after the verdict is written, on its own fresh server, so nothing it does
    # can perturb the per-query seconds above or the exit status below.
    if [[ "${SF025_NO_PLANS:-0}" == "1" ]]; then
        echo "# plan-shape: skipped (SF025_NO_PLANS=1)" | tee -a "$report"
    else
        sf025_plan_channel "$report"
    fi
    log "sweep report: ${report}"
    sf025_final_bad=$((mismatch + ckmismatch + gerr))
    sf025_final_timeouts=${gto}
    sf025_counts_final=1
    # Gate semantics: correctness failures are fatal; timeouts are reported but
    # non-fatal (perf tracking, not a correctness gate). CKMISMATCH is a
    # correctness failure — the right number of wrong rows. Under
    # SF025_PLAN_PIN=1 a moved plan-shape pin is fatal too (set by
    # sf025_plan_channel); otherwise the plan channel stays informational.
    [[ $((mismatch + ckmismatch + gerr + sf025_plan_pin_failed)) -eq 0 ]] || return 1
    # H2: a sweep that compared NOTHING (every query TIMEOUT/SKIP) used to
    # exit 0. Zero comparisons is not a pass — exit 3 SKIP-BLOCKED.
    if [[ "${pass}" -eq 0 ]]; then
        echo "SKIP-BLOCKED: sweep compared 0 queries against the oracle (TIMEOUT=${gto} SKIP=${skip}) — NOT a pass" | tee -a "$report"
        exit 3
    fi
    return 0
}

# cmd_delta [OLD [NEW]] — the status channel on its own, over reports that
# already exist. Costs nothing and touches no server, so "what actually moved
# between those two sweeps?" is answerable at any time, including for the ~90
# reports archived before this channel existed.
cmd_delta() {
    local old="${1:-}" new="${2:-}"
    if [[ -z "${new}" ]]; then
        new=$(ls -t "${OUTDIR}"/sweep-*.txt 2>/dev/null | head -1 || true)
        [[ -n "${new}" ]] || die "no sweep reports in ${OUTDIR}"
    fi
    if [[ -z "${old}" ]]; then
        old=$(ls -t "${OUTDIR}"/sweep-*.txt 2>/dev/null | sed -n 2p || true)
        [[ -n "${old}" ]] || die "only one sweep report in ${OUTDIR} — nothing to diff against"
    fi
    python3 "${SWEEP_DIFF}" "${old}" "${new}"
}

# ------------------------------------------------------------------- status
cmd_status() {
    echo "SF0.25 TSVs   : $([[ -d ${SF025_DATA_DIR} ]] && ls "${SF025_DATA_DIR}"/*.tsv 2>/dev/null | wc -l || echo 0) files (${SF025_DATA_DIR})"
    echo "PG db        : $(${PG_ADMIN} -t -A -c "select count(*) from pg_database where datname='${SF025_PG_DB}'" 2>/dev/null || echo '?') (${SF025_PG_DB} on :${TPCDS_PG_PORT})"
    echo "goopg cluster: $([[ -d ${SF025_GOOPG_DATA} ]] && echo present || echo absent) (${SF025_GOOPG_DATA}, port ${SF025_PORT})"
    echo "oracle       : $([[ -s ${ORACLE} ]] && grep -c '|OK|' "${ORACLE}" || echo 0) OK entries (${ORACLE})"
    ls -t "${OUTDIR}"/sweep-*.txt 2>/dev/null | head -3 | sed 's/^/last sweeps  : /' || true
    ls -t "${OUTDIR}"/plans-*.txt 2>/dev/null | head -3 | sed 's/^/last plans   : /' || true
}

case "${1:-status}" in
build-data)  cmd_build_data ;;
load-pg)     cmd_load_pg ;;
load-goopg)  cmd_load_goopg ;;
oracle)      cmd_oracle ;;
sweep)
    # Stamp only the FULL gate: a QUERIES= subset is a probe, not a gate result,
    # and a given binary (GOOPG_TEST_BINARY) is not the build of this tree.
    if [[ -z "${QUERIES:-}" && -z "${GOOPG_TEST_BINARY:-}" ]]; then
        sf025_stamp_on_exit() {
            local rc=$? res
            res="$(gate_stamp_result_for_rc "${rc}" 3)"
            if [[ "${res}" == "PASS" ]]; then
                if [[ "${sf025_counts_final}" != "1" ]]; then
                    res=FAIL; export GATE_STAMP_REASON="sweep exited 0 without final verdict counters"
                elif (( sf025_final_bad != 0 || sf025_plan_pin_failed != 0 )); then
                    res=FAIL; export GATE_STAMP_REASON="bad=${sf025_final_bad} plan_pin_failed=${sf025_plan_pin_failed}"
                elif (( sf025_final_timeouts > 0 )); then
                    res=FAIL-TIMEOUT; export GATE_STAMP_REASON="TIMEOUT=${sf025_final_timeouts}"
                fi
            fi
            gate_stamp_write tpcds-sf025 "${res}" "${sf025_bin_sha_at_start:+${GOOPG_BIN}}"
            exit "${rc}"
        }
        trap sf025_stamp_on_exit EXIT
    fi
    cmd_sweep ;;
plans)       cmd_plans ;;
delta)       shift; cmd_delta "${1:-}" "${2:-}" ;;
all)         cmd_build_data && cmd_load_pg && cmd_oracle && cmd_load_goopg && cmd_sweep ;;
status)      cmd_status ;;
*)           die "unknown subcommand '$1' (build-data|load-pg|load-goopg|oracle|sweep|plans|delta|all|status)" ;;
esac
