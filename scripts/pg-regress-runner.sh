#!/usr/bin/env bash
#
# pg-regress-runner.sh — run a subset of PostgreSQL's upstream regression
# tests against goopg and report parity %.
#
# D-001 infrastructure: this script is the prerequisite for unlocking the
# deferred D-001 suite in docs/test-port/postgres-oracle-target-inventory.csv.
# As more of goopg's SQL surface area is implemented, the pass rate reported
# here will climb toward 100%.
#
# Usage:
#   # Run a curated "quick" set of self-contained type tests:
#   scripts/pg-regress-runner.sh
#
#   # Run specific named tests:
#   scripts/pg-regress-runner.sh int2 int4 float8 text
#
#   # Run all available tests (slow, many will fail initially):
#   scripts/pg-regress-runner.sh --all
#
#   # Show diff on failure instead of just FAIL:
#   scripts/pg-regress-runner.sh --verbose int2
#
#   # Use an already-running goopg (port 65433):
#   scripts/pg-regress-runner.sh --port 65433 int2
#
# Options:
#   --all              Run all 232 regress tests (not just the quick set).
#   --port PORT        Port of a running goopg (default: auto-start on 15435).
#   --verbose / -v     Print diff on FAIL.
#   --no-setup         Skip running test_setup.sql (for iterating on an
#                      already-initialised DB).
#   --stop-on-first    Exit after first failure.
#   --out-dir DIR      Directory to write per-test diff files (default: tmp/regress-diffs/).
#   --counts-file FILE Append one TSV line per case:
#                      name<TAB>PASS|FAIL|ERROR|TIMEOUT|SKIP<TAB>mismatch<TAB>expected
#   --case-timeout S   Kill a case's psql after S seconds (0 = off, the default);
#                      the case is reported TIMEOUT and the run continues.
#   --update-inventory After the run, write the measured counts into
#                      docs/test-port/postgres-oracle-target-inventory.csv
#                      (cmd/regress-mismatch-update; only `failed` regress rows)
#                      and regenerate docs/test-port/upstream-regress-coverage.md.
#
# Mismatch metric (recorded in the inventory for `failed` cases):
#   mismatch = expected-side '-' lines of the unified diff between the
#              normalised expected .out and the normalised actual output
#              (the '---' file header excluded), i.e. expected lines goopg did
#              not reproduce; expected = line count of the normalised .out.
#
# Test selection:
#   The default "quick" set covers self-contained type/operator tests that
#   do NOT require extensions, tablespaces, or complex server configuration.
#   Run with --all to see the full picture (expect many failures initially).
#
# Output format:
#   PASS  int2      (486 lines)
#   FAIL  int4      (diff: 40 lines, mismatch: 12/470 → tmp/regress-diffs/int4.diff)
#   ...
#   ================================================
#   pg-regress-runner: 12/20 PASS (60.0% parity)
#
# Exit codes:
#   0  all selected tests passed
#   1  at least one test failed
#   2  operational failure
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
PG_BIN="${REPO_ROOT}/postgres/local_install/bin"
PG_LIB="${REPO_ROOT}/postgres/local_install/lib"
REGRESS_SQL="${REPO_ROOT}/postgres/src/test/regress/sql"
REGRESS_EXP="${REPO_ROOT}/postgres/src/test/regress/expected"

export PATH="${PG_BIN}:${PATH}"
export LD_LIBRARY_PATH="${PG_LIB}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}"

# Export the same env vars pg_regress does for the C-language helper libs and
# data files (postgres/src/test/regress/pg_regress.c:734
# setenv("PG_ABS_SRCDIR", inputdir, 1)). test_setup.sql:6-8 imports them via
# \getenv and builds \set filename / \set regresslib from them; without these
# every COPY ... FROM :'filename' fails and the base tables stay empty.
export PG_ABS_SRCDIR="${REGRESS_SQL%/*}"   # postgres/src/test/regress (holds data/ and regress.so)
export PG_LIBDIR="${REGRESS_SQL%/*}"
export PG_DLSUFFIX=".so"
# pg_regress.c:735 also exports PG_ABS_BUILDDIR = outputdir (server-side COPY
# TO/FROM 'filename' tests like copyencoding.sql write under
# ${outputdir}/results/); without it :abs_builddir stays a literal, unset psql
# variable and every such COPY fails to open the resulting bogus path.
export PG_ABS_BUILDDIR="${REGRESS_SQL%/*}"
mkdir -p "${PG_ABS_BUILDDIR}/results"

# Export the same session-format env vars pg_regress sets before invoking each
# test's psql client (postgres/src/test/regress/pg_regress.c:783-796), so the
# expected/*.out files (captured under Postgres/MDY datestyle, America/Los_Angeles
# timezone, and postgres_verbose interval style) compare against a matching
# session instead of goopg's ISO/MDY session defaults. Append to any
# caller-supplied PGOPTIONS rather than clobbering it, matching pg_regress.c's
# own append behavior.
export PGTZ="America/Los_Angeles"
export PGDATESTYLE="Postgres, MDY"
export PGOPTIONS="${PGOPTIONS:+${PGOPTIONS} }-c intervalstyle=postgres_verbose"

# -------------------------------------------------------------------------- #
# Defaults
# -------------------------------------------------------------------------- #
PORT=15435
AUTO_START=1
RUN_ALL=0
VERBOSE=0
RUN_SETUP=1
STOP_ON_FIRST=0
OUT_DIR="${REPO_ROOT}/tmp/regress-diffs"
COUNTS_FILE=""
CASE_TIMEOUT=0
UPDATE_INVENTORY=0
NAMED_TESTS=()

# Quick set: self-contained type/operator tests that don't require extensions,
# shared objects, tablespaces, or complex pre-existing state beyond test_setup.
QUICK_TESTS=(
    int2 int4 int8
    float4 float8
    numeric
    boolean
    char varchar
    text
    bit bitstring
    date time timetz
    timestamp timestamptz
    interval
    abstime reltime tinterval
    inet
    macaddr macaddr8
    money
    point lseg box path polygon circle
    geometry
    uuid
    json jsonb
    arrays
    multirangetypes
    rangetypes
    enum
    regex
    comments
    expressions
    select
    select_distinct
    select_having
    subselect
    union
    case
    limit
    aggregates
    groupingsets
    window
    join
    strings
    numerology
    type_sanity
)

# -------------------------------------------------------------------------- #
# Argument parsing
# -------------------------------------------------------------------------- #
while [[ $# -gt 0 ]]; do
    case "$1" in
        --all)           RUN_ALL=1; shift ;;
        --port)          PORT="$2"; AUTO_START=0; shift 2 ;;
        -v|--verbose)    VERBOSE=1; shift ;;
        --no-setup)      RUN_SETUP=0; shift ;;
        --stop-on-first) STOP_ON_FIRST=1; shift ;;
        --out-dir)       OUT_DIR="$2"; shift 2 ;;
        --counts-file)   COUNTS_FILE="$2"; shift 2 ;;
        --case-timeout)  CASE_TIMEOUT="$2"; shift 2 ;;
        --update-inventory) UPDATE_INVENTORY=1; shift ;;
        --) shift; NAMED_TESTS+=("$@"); break ;;
        -*) echo "Unknown option: $1" >&2; exit 2 ;;
        *)  NAMED_TESTS+=("$1"); shift ;;
    esac
done

# -------------------------------------------------------------------------- #
# Determine test list
# -------------------------------------------------------------------------- #
if [[ ${#NAMED_TESTS[@]} -gt 0 ]]; then
    TESTS=("${NAMED_TESTS[@]}")
elif [[ "$RUN_ALL" -eq 1 ]]; then
    # All tests with a .sql file and a corresponding .out file
    TESTS=()
    while IFS= read -r f; do
        name="$(basename "$f" .sql)"
        [[ -f "${REGRESS_EXP}/${name}.out" ]] && TESTS+=("$name")
    done < <(find "${REGRESS_SQL}" -maxdepth 1 -name '*.sql' ! -name 'test_setup.sql' | sort)
else
    TESTS=("${QUICK_TESTS[@]}")
fi

# -------------------------------------------------------------------------- #
# Server lifecycle
# -------------------------------------------------------------------------- #
GOOPG_DATADIR="${REPO_ROOT}/tmp/regress-goopg-data"
GOOPG_LOG="${REPO_ROOT}/tmp/regress-goopg.log"
SERVER_PID=""
# cleanup() releases only what THIS invocation created (M0146-0056). It used
# to stop the shared `goopg-regress-runner.scope` and `rm -rf` the shared
# datadir on every exit — including the exit-2 refusal of a second runner
# whose port check found the first one's server. That second runner killed
# the first run's server and deleted its datadir mid-run; with the timing
# shifted, the surviving server reopens freshly initialised catalog files
# under cached pages that route past their end (`pin leaf blk 22: short read
# at block` on pg_class_relname_nsp_index 2663, and every later CREATE fails).
OWN_DATADIR=0
OWN_SCOPE=0

cleanup() {
    [[ "$AUTO_START" -eq 0 ]] && return 0
    if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
        kill -KILL "$SERVER_PID" 2>/dev/null || true
    fi
    if [[ "$OWN_SCOPE" -eq 1 ]] && command -v systemctl >/dev/null 2>&1; then
        systemctl --user stop "goopg-regress-runner.scope" 2>/dev/null || true
        systemctl --user reset-failed "goopg-regress-runner.scope" 2>/dev/null || true
    fi
    if [[ "$OWN_DATADIR" -eq 1 ]]; then
        rm -rf "${GOOPG_DATADIR}"
    fi
}
trap cleanup EXIT INT TERM

if [[ "$AUTO_START" -eq 1 ]]; then
    # One auto-started runner per port at a time, across every worktree: the
    # port, the scope name and (within one tree) the datadir are shared. The
    # lock is taken before anything is touched, so a refused runner leaves
    # the running one alone.
    # The server inherits the lock descriptor, so the lock is held until the
    # previous run's server has really exited; a back-to-back invocation (an
    # A/B pair) waits for that instead of failing.
    RUNNER_LOCK="/tmp/goopg-regress-runner-${PORT}.lock"
    exec 9>"${RUNNER_LOCK}"
    if ! flock -w 120 9; then
        echo "pg-regress-runner: another pg-regress-runner holds port ${PORT} (${RUNNER_LOCK})." >&2
        echo "  Refusing to start after waiting 120s; wait for it to finish." >&2
        exit 2
    fi
fi

if [[ "$AUTO_START" -eq 1 ]]; then
    # Guard: refuse to run if ${PORT} is already answering. Without this the
    # readiness probe below is satisfied by SOMEBODY ELSE'S server (a stale
    # orphan from a killed run, or a concurrent Ralph loop's A/B worktree
    # server), our own goopg never binds, and every psql silently measures the
    # foreign server. The run still prints a plausible "FAIL <case> (N lines)"
    # — a fabricated case size that then gets recorded in fix_plan.md and the
    # deferral ledger as fact. Observed 2026-08-29: sqljson_queryfuncs sized as
    # "1291 diff lines" that were 1290 expected-only lines plus one
    # "connection refused". Fail loudly instead.
    if pg_isready -h 127.0.0.1 -p "${PORT}" -U postgres -q 2>/dev/null; then
        echo "pg-regress-runner: port ${PORT} is ALREADY in use by another server." >&2
        echo "  Refusing to auto-start: results would silently measure that server." >&2
        echo "  Reap the orphan (systemctl --user stop <scope>, or goopg stop -D <dir>)" >&2
        echo "  or point at it deliberately with --port ${PORT}." >&2
        exit 2
    fi

    echo "pg-regress-runner: building goopg..."
    (cd "${REPO_ROOT}" && go build -o bin/goopg ./cmd/goopg 2>&1)

    echo "pg-regress-runner: initialising data dir..."
    OWN_DATADIR=1
    rm -rf "${GOOPG_DATADIR}"
    "${REPO_ROOT}/bin/goopg" init --locale=C -D "${GOOPG_DATADIR}"
    echo "max_prepared_transactions = 2" >>"${GOOPG_DATADIR}/postgresql.conf" # as pg_regress

    echo "pg-regress-runner: starting goopg on :${PORT}..."
    mkdir -p "$(dirname "${GOOPG_LOG}")"
    OWN_SCOPE=1
    GOOPG_CG_UNIT="goopg-regress-runner" \
        "${REPO_ROOT}/scripts/goopg-test-run.sh" \
        "${REPO_ROOT}/bin/goopg" start \
        -D "${GOOPG_DATADIR}" --listen "127.0.0.1:${PORT}" \
        >"${GOOPG_LOG}" 2>&1 &

    timeout 30 bash -c \
        "until pg_isready -h 127.0.0.1 -p ${PORT} -U postgres -q; do sleep 1; done"

    SERVER_PID="$(head -1 "${GOOPG_DATADIR}/postmaster.pid" 2>/dev/null || true)"
    # An empty SERVER_PID means our own postmaster.pid was never written, i.e.
    # whatever answered pg_isready above is NOT the server we started. cleanup()
    # keys its kill on SERVER_PID, so this also used to leave the run both
    # measuring and never reaping a foreign process. (The banner printed a bare
    # "server ready (pid=)" and the run continued.)
    if [[ -z "$SERVER_PID" ]] || ! kill -0 "$SERVER_PID" 2>/dev/null; then
        echo "pg-regress-runner: goopg did not start (no live pid in ${GOOPG_DATADIR}/postmaster.pid)." >&2
        echo "  Server log: ${GOOPG_LOG}" >&2
        exit 2
    fi
    echo "pg-regress-runner: server ready (pid=${SERVER_PID})"
fi

# -------------------------------------------------------------------------- #
# Connectivity check
# -------------------------------------------------------------------------- #
if ! pg_isready -h 127.0.0.1 -p "${PORT}" -U postgres -q 2>/dev/null; then
    echo "pg-regress-runner: goopg not reachable on port ${PORT}" >&2
    exit 2
fi

PSQL=(psql -h 127.0.0.1 -p "${PORT}" -U postgres -d postgres --no-psqlrc -X -a -q \
    -v HIDE_TABLEAM=on -v HIDE_TOAST_COMPRESSION=on)

# -------------------------------------------------------------------------- #
# Run test_setup.sql (best-effort: goopg may not support everything)
# -------------------------------------------------------------------------- #
# is_named_test: true if $1 is one of the caller-requested named tests
# (NAMED_TESTS[@]), which is fully populated by line 151, above this block.
# Used below to skip a setup prerequisite that is ALSO the requested named
# test itself, so it does not run twice against the same live DB (M0134-0048).
is_named_test() {
    local n
    for n in "${NAMED_TESTS[@]}"; do
        [[ "$n" == "$1" ]] && return 0
    done
    return 1
}

if [[ "$RUN_SETUP" -eq 1 ]]; then
    # test_setup.sql is excluded from --all discovery (it is the prerequisite,
    # not a case), but it CAN be requested by name — and then it must run
    # exactly once, as the test, like the four prerequisites below (M0134-0048).
    # Running it twice is not merely redundant: the second pass COPYs the same
    # rows into already-populated onek/tenk1, and before M0134-0177 that fed
    # duplicate keys into the indexes create_index.sql had just built and
    # panicked the backend out of the B-tree split
    # (nbtree.mustInsertItemSorted, "not enough free space in page"), so the
    # case reported "psql lost the connection" instead of a diff.
    if is_named_test "test_setup"; then
        echo "pg-regress-runner: skipping ALL setup (test_setup is the requested named test — it will run once, as the test itself, on a clean DB)"
        RUN_SETUP=0
    else
        echo "pg-regress-runner: running test_setup.sql (errors are expected for unimplemented features)..."
        # Run the file un-stripped: \getenv/\set are standard psql meta-commands
        # (the vars come from PG_ABS_SRCDIR/PG_LIBDIR/PG_DLSUFFIX exported above),
        # and test_setup.sql has no \setenv. Best-effort: the C-language regresslib
        # CREATE FUNCTIONs cannot load in goopg, so tolerate their failures.
        "${PSQL[@]}" -f "${REGRESS_SQL}/test_setup.sql" >/dev/null 2>&1 || true
    fi
fi
# The four prerequisites below all read tables test_setup.sql creates, so they
# are pointless (and DB-polluting) when test_setup itself is the case under
# test — RUN_SETUP was cleared above for exactly that reason.
if [[ "$RUN_SETUP" -eq 1 ]]; then
    # create_misc.sql creates the a_star/b_star/c_star/d_star/e_star/f_star
    # single/multiple-inheritance chain that select_parallel.sql:23 reads
    # (select round(avg(aa)), sum(aa) from a_star). Upstream runs it as a
    # first-group prerequisite before create_index, and select_parallel,
    # join, and with all depend on it (postgres/src/test/regress/
    # parallel_schedule:45,62,88,114). Best-effort like the siblings: goopg
    # may not support every construct in the file, but the tables that do
    # get created must persist so the separate psql -f of select_parallel.sql
    # sees them in the same 'postgres' DB.
    if is_named_test "create_misc"; then
        echo "pg-regress-runner: skipping create_misc.sql prerequisite (it is also the requested named test — will run once, as the test itself)"
    else
        echo "pg-regress-runner: running create_misc.sql (a_star..f_star inheritance chain for select_parallel.sql)..."
        "${PSQL[@]}" -f "${REGRESS_SQL}/create_misc.sql" >/dev/null 2>&1 || true
    fi
    # create_index.sql creates the btree indexes (tenk1_unique1/unique2/
    # hundred/thous_tenthous, tenk2_unique1/unique2, onek_*) that the S6
    # min/max rewrite needs so aggregates.sql's min/max blocks plan as
    # Index Only Scan [Backward] instead of falling back to Seq Scan
    # (postgres/src/test/regress/sql/create_index.sql:24-34). Upstream runs it
    # as a first-group prerequisite before aggregates
    # (postgres/src/test/regress/parallel_schedule). Best-effort like the
    # siblings: the btree CREATE INDEXes at create_index.sql:12-34 come first,
    # so an early timeout 300 still leaves tenk1/tenk2/onek indexed.
    if is_named_test "create_index"; then
        echo "pg-regress-runner: skipping create_index.sql prerequisite (it is also the requested named test — will run once, as the test itself)"
    else
        echo "pg-regress-runner: running create_index.sql (btree indexes for aggregates.sql)..."
        timeout 300 "${PSQL[@]}" -f "${REGRESS_SQL}/create_index.sql" >/dev/null 2>&1 || true
    fi
    # create_view.sql creates the views (street, iexit, toyemp,
    # my_property_normal/my_property_secure, and friends) that
    # select_views.sql references throughout. Upstream runs create_view in
    # the same schedule group as create_index (postgres/src/test/regress/
    # parallel_schedule:46), and the very next group's comment says it
    # explicitly: "select_views depends on create_view"
    # (postgres/src/test/regress/parallel_schedule:103,105). Best-effort like
    # the siblings: goopg may not support every view form in the file, but
    # the views that do get created must persist so the separate psql -f of
    # select_views.sql sees them in the same 'postgres' DB.
    if is_named_test "create_view"; then
        echo "pg-regress-runner: skipping create_view.sql prerequisite (it is also the requested named test — will run once, as the test itself)"
    else
        echo "pg-regress-runner: running create_view.sql (street/iexit/toyemp/my_property_secure etc. for select_views.sql)..."
        "${PSQL[@]}" -f "${REGRESS_SQL}/create_view.sql" >/dev/null 2>&1 || true
    fi
    # create_aggregate.sql defines the user-defined aggregates that
    # aggregates.sql references (newavg/newsum/newcnt/oldcnt/aggfstr/aggfns/
    # sum2/least_agg/cleast_agg/test_rank/test_percentile_disc). Upstream runs
    # it as a first-group prerequisite before aggregates
    # (postgres/src/test/regress/parallel_schedule:51). Best-effort like
    # test_setup.sql: goopg may not support every CREATE AGGREGATE form, but
    # the ones it does support must persist so the separate psql -f of
    # aggregates.sql sees them in the same 'postgres' DB.
    if is_named_test "create_aggregate"; then
        echo "pg-regress-runner: skipping create_aggregate.sql prerequisite (it is also the requested named test — will run once, as the test itself)"
    else
        echo "pg-regress-runner: running create_aggregate.sql (user-defined aggregates for aggregates.sql)..."
        "${PSQL[@]}" -f "${REGRESS_SQL}/create_aggregate.sql" >/dev/null 2>&1 || true
    fi
    # amutils.sql's own header names its prerequisites explicitly ("amutils
    # depends on geometry, create_index_spgist, hash_index, brin" —
    # postgres/src/test/regress/parallel_schedule:79) — it reads indexes
    # (gcircleind, sp_radix_ind/sp_quad_ind, hash_i4_index, brinidx) those
    # four files create rather than creating any of its own. Gated on
    # amutils being requested (unlike the four prereqs above, nothing else
    # in QUICK_TESTS/the named-test set needs this heavier quartet run
    # every time). M0134-0090.
    if is_named_test "amutils"; then
        for prereq in geometry create_index_spgist hash_index brin; do
            if is_named_test "${prereq}"; then
                echo "pg-regress-runner: skipping ${prereq}.sql prerequisite (it is also the requested named test — will run once, as the test itself)"
            else
                echo "pg-regress-runner: running ${prereq}.sql (amutils.sql index prerequisite)..."
                timeout 300 "${PSQL[@]}" -f "${REGRESS_SQL}/${prereq}.sql" >/dev/null 2>&1 || true
            fi
        done
    fi
    echo "pg-regress-runner: setup done."
fi

# -------------------------------------------------------------------------- #
# Normalisation: applied to both actual and expected before diff.
# -------------------------------------------------------------------------- #
normalise_output() {
    sed \
        -e '/^Time: /d' \
        -e 's/[[:space:]]*$//' \
        -e '/^$/d' \
    | awk '
        {
            # Collapse internal multi-space runs to 2 spaces (column alignment)
            gsub(/  +/, "  ")
            print
        }
    '
}

# -------------------------------------------------------------------------- #
# Run one test
# Returns: 0=PASS, 1=FAIL, 2=SKIP, 3=OPERATIONAL ERROR (connection lost —
# the capture is not a usable diff and must not be counted as a result)
# -------------------------------------------------------------------------- #
mkdir -p "${OUT_DIR}"

if [[ "$UPDATE_INVENTORY" -eq 1 && -z "$COUNTS_FILE" ]]; then
    COUNTS_FILE="${OUT_DIR}/mismatch-counts.tsv"
    : > "${COUNTS_FILE}"
fi

# record_counts NAME RESULT MISMATCH EXPECTED — one TSV line per case for
# cmd/regress-mismatch-update (no-op without --counts-file/--update-inventory).
record_counts() {
    [[ -n "${COUNTS_FILE}" ]] || return 0
    printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >> "${COUNTS_FILE}"
}

run_test() {
    local name="$1"
    local sql_file="${REGRESS_SQL}/${name}.sql"
    local exp_file="${REGRESS_EXP}/${name}.out"
    local diff_file="${OUT_DIR}/${name}.diff"

    if [[ ! -f "$sql_file" ]]; then
        echo "SKIP  ${name}  (no .sql file)"
        record_counts "$name" SKIP "" ""
        return 2
    fi
    if [[ ! -f "$exp_file" ]]; then
        echo "SKIP  ${name}  (no .out file)"
        record_counts "$name" SKIP "" ""
        return 2
    fi

    local actual_raw actual_norm expected_norm
    actual_raw="$(mktemp)"
    actual_norm="$(mktemp)"
    expected_norm="$(mktemp)"

    # Run the .sql file; capture combined stdout+stderr.
    # Use a stdin redirect (<) rather than -f, mirroring pg_regress
    # (postgres/src/test/regress/pg_regress_main.c:74-75): with -f, psql sets
    # pset.inputfile and prepends a "psql:<abs-path>:<line>:" locus prefix to
    # every server error line (psql command.c setFile / startup.c
    # log_locus_callback), while a stdin redirect leaves pset.inputfile NULL so
    # errors come out bare, matching the expected .out files byte-for-byte.
    # The -a echo-all flag is preserved (it lives in the PSQL array above), so
    # the echoed SQL still matches the expected output.
    local prc=0
    if [[ "${CASE_TIMEOUT}" -gt 0 ]]; then
        timeout "${CASE_TIMEOUT}" "${PSQL[@]}" < "${sql_file}" >"${actual_raw}" 2>&1 || prc=$?
    else
        "${PSQL[@]}" < "${sql_file}" >"${actual_raw}" 2>&1 || prc=$?
    fi

    # timeout(1) exits 124 when it killed the client. The server may still be
    # executing the case's last statement; the capture is a truncated prefix,
    # so it is not a usable diff. Later cases open their own connection.
    if [[ "${CASE_TIMEOUT}" -gt 0 && "$prc" -eq 124 ]]; then
        echo "TIMEOUT ${name}  (psql killed after ${CASE_TIMEOUT}s — NOT a valid diff)"
        record_counts "$name" TIMEOUT "" ""
        rm -f "${actual_raw}" "${actual_norm}" "${expected_norm}"
        return 4
    fi

    # psql exits 2 when "connection to server went bad and the session was not
    # interactive" (postgres/doc/src/sgml/ref/psql-ref.sgml, "Exit Status"):
    # either it never connected, or the backend died mid-case. Neither produces
    # a meaningful diff — the capture is a truncated prefix plus one libpq
    # error line, which diffs against the whole expected file and reports a
    # believable-looking case size. Ordinary in-case SQL errors do NOT set this
    # (no ON_ERROR_STOP), so this only fires on real connectivity loss.
    if [[ "$prc" -eq 2 ]]; then
        echo "ERROR ${name}  (psql lost the connection — NOT a valid diff)"
        record_counts "$name" ERROR "" ""
        sed -n '$p' "${actual_raw}" | sed 's/^/      /'
        rm -f "${actual_raw}" "${actual_norm}" "${expected_norm}"
        return 3
    fi

    normalise_output < "${actual_raw}" > "${actual_norm}"

    # pg_regress results_differ (pg_regress.c): compare with <case>.out and
    # every alternative <case>_0.out .. <case>_9.out; an exact match with
    # any of them passes, otherwise the alternative with the fewest diff
    # lines is the one reported. M0150-0149.
    local cand best="" best_lines=-1 cand_norm cand_lines
    cand_norm="$(mktemp)"
    for cand in "${exp_file}" "${REGRESS_EXP}/${name}"_{0..9}.out; do
        [[ -f "$cand" ]] || continue
        normalise_output < "$cand" > "${cand_norm}"
        if cmp -s "${cand_norm}" "${actual_norm}"; then
            best="$cand"
            best_lines=0
            break
        fi
        cand_lines="$(diff "${cand_norm}" "${actual_norm}" | wc -l)"
        if [[ "$best_lines" -lt 0 || "$cand_lines" -lt "$best_lines" ]]; then
            best="$cand"
            best_lines="$cand_lines"
        fi
    done
    rm -f "${cand_norm}"
    local variant=""
    [[ "$best" != "${REGRESS_EXP}/${name}.out" ]] && variant=", vs ${best##*/}"
    exp_file="$best"
    normalise_output < "${exp_file}"   > "${expected_norm}"

    local exp_lines
    exp_lines="$(wc -l < "${expected_norm}")"

    if diff --unified=5 "${expected_norm}" "${actual_norm}" > "${diff_file}" 2>&1; then
        echo "PASS  ${name}  (${exp_lines} lines, mismatch: 0/${exp_lines}${variant})"
        record_counts "$name" PASS 0 "${exp_lines}"
        rm -f "${actual_raw}" "${actual_norm}" "${expected_norm}" "${diff_file}"
        return 0
    else
        local diff_lines
        diff_lines="$(wc -l < "${diff_file}")"
        # Expected-side lines goopg did not reproduce: '-' lines past the
        # two-line '--- / +++' file header.
        local mismatch
        mismatch="$(tail -n +3 "${diff_file}" | grep -c '^-' || true)"
        echo "FAIL  ${name}  (diff: ${diff_lines} lines, mismatch: ${mismatch}/${exp_lines}${variant} → ${diff_file})"
        record_counts "$name" FAIL "${mismatch}" "${exp_lines}"
        if [[ "$VERBOSE" -eq 1 ]]; then
            cat "${diff_file}"
        fi
        rm -f "${actual_raw}" "${actual_norm}" "${expected_norm}"
        return 1
    fi
}

# -------------------------------------------------------------------------- #
# Main loop
# -------------------------------------------------------------------------- #
pass=0
fail=0
skip=0
oper=0
tmo=0
total=${#TESTS[@]}

echo "pg-regress-runner: running ${total} tests against goopg:${PORT}"
echo "----------------------------------------------------------------------"

for t in "${TESTS[@]}"; do
    rc=0
    run_test "$t" || rc=$?
    case "$rc" in
        0) pass=$((pass + 1)) ;;
        1) fail=$((fail + 1)); [[ "$STOP_ON_FIRST" -eq 1 ]] && break ;;
        2) skip=$((skip + 1)) ;;
        4) tmo=$((tmo + 1)) ;;
        # Connection loss: the server is gone or was never ours. Every later
        # case would be fabricated the same way, so stop rather than emit a
        # sweep of meaningless diffs.
        3) oper=$((oper + 1)); break ;;
    esac
done

echo "======================================================================"
pct=0
if [[ $((pass + fail)) -gt 0 ]]; then
    pct=$(awk "BEGIN {printf \"%.1f\", ${pass}*100/(${pass}+${fail})}")
fi
echo "pg-regress-runner: ${pass}/$((pass+fail)) PASS (${pct}% parity, ${skip} skipped, ${tmo} timed out)"
echo "  diffs in: ${OUT_DIR}/"

if [[ "$UPDATE_INVENTORY" -eq 1 ]]; then
    if [[ $oper -gt 0 ]]; then
        echo "pg-regress-runner: --update-inventory skipped — run ABORTED, counts incomplete." >&2
    else
        echo "pg-regress-runner: updating inventory from ${COUNTS_FILE}..."
        (cd "${REPO_ROOT}" && go run ./cmd/regress-mismatch-update --counts "${COUNTS_FILE}" \
            && go run ./cmd/gen-regress-coverage)
    fi
fi

if [[ $oper -gt 0 ]]; then
    echo "pg-regress-runner: ABORTED — lost the server connection mid-run." >&2
    echo "  The counts above are INCOMPLETE and no case size from this run is usable." >&2
    [[ "$AUTO_START" -eq 1 ]] && echo "  Server log: ${GOOPG_LOG}" >&2
    exit 2
fi
if [[ $fail -gt 0 ]]; then
    exit 1
fi
exit 0
