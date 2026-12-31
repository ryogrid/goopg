#!/usr/bin/env python3
"""summarize.py — S3 classification for the nightly batch.

Reads the run dir's stage outputs, joins them against the repo's authority
CSVs, and emits:
  <run>/summary.json, <run>/summary.md   (ci/design/04 §D)
  ci/logs/action-items.md                (ci/design/07 §A — stable path)
  ci/logs/history.jsonl                  (one condensed line per run)

Exit code IS the batch verdict: 0 pass / 2 fail / 3 inconclusive.

Classification (ci/design/02 §B):
  - any go-test FAIL in units/race/testport            -> regression
  - regress mismatch-skip of a baseline-`pass` case    -> regression
  - pgbench failed txns / stage fail                   -> regression
  - tpch spotcheck mismatch / query error / row-anchor -> regression
  - tpch timeout / not-run(budget) / total > 2x base   -> perf-drastic (fail)
  - build failure                                      -> regression (fail(build))
  - signal-9 kill with no test FAIL                    -> resource-kill (inconclusive)
  - build broke DURING a stage (tree edited mid-run)   -> build-kill: ONE item,
    every test failing at/after the break is unattributable (inconclusive)
  - expected-fail (ci/batch/expected-failures.csv) hit -> informational
  - expected-fail PASS                                 -> promotable notice
"""

import argparse
import csv
import json
import os
import re
import sys
from datetime import datetime, timezone

TPCH_BASELINE_TOTAL_S = 1469  # tpch_power_test_20260526.md; 2x rule per design 04 §C


# --------------------------------------------------------------------------- io
def read_file(path):
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            return f.read()
    except OSError:
        return ""


def read_csv(path):
    try:
        with open(path, newline="", encoding="utf-8") as f:
            return list(csv.DictReader(f))
    except OSError:
        return []


def regress_baseline(repo_root):
    """Map regress case name -> status from the consolidated inventory CSV.

    `name` is the item_path basename minus the .sql/.out extension
    (postgres/src/test/regress/sql/boolean.sql -> "boolean"). Keeping the
    extension would make every `baseline.get(case) == "pass"` lookup return
    None and silently disable the regress divergence gate.
    """
    return {
        os.path.splitext(os.path.basename(r["item_path"]))[0]: r["status"]
        for r in read_csv(os.path.join(repo_root, "docs/test-port/postgres-oracle-target-inventory.csv"))
        if r.get("suite_id") == "regress-sql" and r.get("item_path")
    }


def read_stage_statuses(run_dir):
    out = {}
    d = os.path.join(run_dir, "stages")
    if not os.path.isdir(d):
        return out
    for fn in os.listdir(d):
        if not fn.endswith(".status"):
            continue
        parts = read_file(os.path.join(d, fn)).split()
        name = fn[: -len(".status")]
        status = parts[0] if parts else "unknown"
        elapsed = int(parts[1]) if len(parts) > 1 and parts[1].isdigit() else None
        out[name] = {"status": status, "elapsed_s": elapsed}
    return out


# ------------------------------------------------------------------ go test -v
RUN_RE = re.compile(r"^=== RUN\s+(\S+)")
CONT_RE = re.compile(r"^=== CONT\s+(\S+)")
PAUSE_RE = re.compile(r"^=== PAUSE\s+(\S+)")
RESULT_RE = re.compile(r"^\s*--- (PASS|FAIL|SKIP): (\S+) \(([\d.]+)s\)")
PKG_FAIL_RE = re.compile(r"^FAIL\s+(\S+)(\s|$)")


def parse_go_test(log_text):
    """Return (results: name -> (status, elapsed), skip_reasons, failed_pkgs).

    Attribution of body lines follows `=== RUN` / `=== CONT` (t.Parallel tests
    resume via CONT; attributing to the last RUN would mix reasons across
    interleaved parallel subtests — the isolation suite is parallel).
    """
    results, skip_reasons, failed_pkgs = {}, {}, []
    current = None
    pending = {}  # name -> accumulated log text while the (sub)test runs
    for line in log_text.splitlines():
        m = RUN_RE.match(line) or CONT_RE.match(line)
        if m:
            current = m.group(1)
            pending.setdefault(current, [])
            continue
        if PAUSE_RE.match(line):
            current = None
            continue
        m = RESULT_RE.match(line)
        if m:
            status, name, elapsed = m.group(1), m.group(2), m.group(3)
            results[name] = (status, elapsed)
            if status == "SKIP" and pending.get(name):
                skip_reasons[name] = "\n".join(pending[name])
            continue
        m = PKG_FAIL_RE.match(line)
        if m:
            failed_pkgs.append(m.group(1))
            continue
        if current is not None:
            pending.setdefault(current, []).append(line.strip())
    return results, skip_reasons, failed_pkgs


GO_TIMEOUT_RE = re.compile(r"^panic: test timed out after (\S+)")


def go_test_timeouts(log_text):
    """[(budget, [top-level tests running])] for each `-timeout` panic.

    A go test that exceeds -timeout panics with "test timed out after <d>"
    and lists the tests still running; the test it interrupted prints no
    `--- FAIL` line and every test after it never starts. Without this the
    stage fell through to "FAILED with no parseable cause"
    (AI-20261223-011648-001, nine nights in a row).
    """
    out = []
    lines = log_text.splitlines()
    for i, line in enumerate(lines):
        m = GO_TIMEOUT_RE.match(line)
        if not m:
            continue
        running = []
        j = i + 1
        if j < len(lines) and lines[j].strip() == "running tests:":
            j += 1
            while j < len(lines) and lines[j].startswith("\t"):
                name = lines[j].strip().split(" ")[0]
                if name and "/" not in name:
                    running.append(name)
                j += 1
        out.append((m.group(1), running))
    return out


def looks_resource_killed(log_text):
    return bool(re.search(r"signal: killed|Killed\b|exit status 137", log_text))


# The Go toolchain prefixes a package's build errors with `# <import path>` and
# renders each error as `file.go:LINE:COL: msg`. A test-log line is
# `file_test.go:LINE: msg` (no column), so the two-number form does not collide
# with test output. Either signature is accepted because a fixture may capture
# only the error line, or only the header, into its t.Errorf text.
GO_BUILD_PKG_RE = re.compile(r"#\s+github\.com/goopg/goopg/\S+\s*$")
GO_COMPILE_ERR_RE = re.compile(r"\S+\.go:\d+:\d+: \S")
TOP_FAIL_RE = re.compile(r"^--- FAIL: (\S+) \(")


def build_error_line(log_text):
    """Index of the first line showing a Go BUILD failure, or None.

    Used as a boundary, not just a flag: the nightly compiles the live working
    tree, so a Ralph loop committing mid-run can break the build AFTER
    preflight's `make build` already passed. Every test that fails at or after
    this line ran against a tree that does not compile and says nothing about
    the code; every test that failed BEFORE it is a real result and must still
    be reported (on 2026-08-06 `TestPort_IsolationEvalPlanQual` — a genuine
    six-night regression — failed 600 lines above the boundary).
    """
    for i, line in enumerate(log_text.splitlines()):
        if GO_BUILD_PKG_RE.search(line) or GO_COMPILE_ERR_RE.search(line):
            return i
    return None


def top_fail_lines(log_text):
    """name -> line index of its top-level `--- FAIL:` line.

    Subtest failures are indented, so the `^` anchor keeps this to top-level
    tests — the same granularity the testport action items use.
    """
    out = {}
    for i, line in enumerate(log_text.splitlines()):
        m = TOP_FAIL_RE.match(line)
        if m:
            out.setdefault(m.group(1), i)
    return out


def stage_fingerprints(run_dir):
    """stage -> the source fingerprint recorded when that stage started.

    Written by run_stage (ci/batch/run-nightly.sh); absent for runs predating
    the stamp, in which case drift detection silently degrades to "unknown".
    """
    out = {}
    d = os.path.join(run_dir, "stages")
    try:
        names = os.listdir(d)
    except OSError:
        return out
    for fn in names:
        if fn.endswith(".fp"):
            fp = read_file(os.path.join(d, fn)).strip()
            if fp:
                out[fn[: -len(".fp")]] = fp
    return out


def tree_drift_cause(run_dir, stage):
    """Why the build broke mid-run, attributed from the stage fingerprints.

    The nightly compiles the LIVE working tree (ci/batch/run-nightly.sh runs in
    REPO_ROOT — there is no clone or worktree), so a concurrent Ralph loop
    editing a file between two stages breaks the build under a stage that
    preflight's `make build` already cleared. run_stage stamps a source
    fingerprint per stage precisely so this can be proven rather than guessed.
    """
    fps = stage_fingerprints(run_dir)
    try:
        start_fp = (json.loads(read_file(os.path.join(run_dir, "meta.json")) or "{}")
                    .get("source_fp") or "").strip()
    except ValueError:
        start_fp = ""
    stage_fp = fps.get(stage, "")
    if start_fp and stage_fp and stage_fp != start_fp:
        return (f"the working tree MUTATED mid-run (preflight fp {start_fp}, "
                f"{stage} fp {stage_fp}) — a concurrent edit/commit, not a code regression")
    return ("the working tree is built live, so a concurrent edit/commit is the "
            "likely cause; no stage fingerprints available to confirm")


PKG_LINE_RE = re.compile(r"^(ok|FAIL|\?)\s+(\S+)")


def split_go_test_pkg_blocks(log_text):
    """Split a `go test` (non -v) log into per-package (pkg, status, block_text).

    Each block accumulates every line since the previous package-summary line
    up to and including its own ("ok"/"FAIL"/"?") summary line, so a kill
    signature or assertion dump is attributed to the package that produced it
    — not the whole multi-package log. Without this, one package's genuine
    `--- FAIL` anywhere in a ~40-package combined log (e.g. a real assertion
    failure in an unrelated package) masks the resource-kill signature on
    every OTHER package that was purely SIGKILLed/timed-out by the shared
    cgroup memory cap in the same run, misclassifying them as regressions
    (observed 2026-07-15: `internal/wal`'s one real `--- FAIL` caused
    `cmd/goopg`/`internal/access/amcheck`/`internal/mvcc` — all pure resource kills
    under nightly's `-p=4`/`GOMEMLIMIT=5GiB`/`MemoryMax=8G` — to be reported
    as regressions for multiple consecutive nightly runs).
    """
    blocks = []
    buf = []
    for line in log_text.splitlines():
        buf.append(line)
        m = PKG_LINE_RE.match(line)
        if m:
            blocks.append((m.group(2), m.group(1), "\n".join(buf)))
            buf = []
    return blocks


# -------------------------------------------------------------------- tpch csv
def parse_timings(path):
    rows = []
    for r in read_csv(path):
        rows.append(
            {
                "query": r.get("query", ""),
                "elapsed_s": float(r["elapsed_s"]) if r.get("elapsed_s") else None,
                "rows": int(r["rows"]) if r.get("rows") else None,
                "status": r.get("status", ""),
            }
        )
    return rows


# ------------------------------------------------------------------- item model
class Items:
    def __init__(self):
        self.regressions = []      # gating -> fail
        self.perf_drastic = []     # gating -> fail
        self.resource_kills = []   # -> inconclusive (when no regressions)
        self.build_kills = []      # mid-run build break -> inconclusive, ONE item
        self.known_fails = []      # informational
        self.promotable = []       # notices
        self.notes = []            # informational

    def add_regression(self, subject, what, repro, evidence, kind="regression"):
        self.regressions.append(
            {"kind": kind, "subject": subject, "what": what, "repro": repro, "evidence": evidence}
        )

    def add_perf(self, subject, what, repro, evidence):
        self.perf_drastic.append(
            {"kind": "perf-drastic", "subject": subject, "what": what, "repro": repro, "evidence": evidence}
        )


# --------------------------------------------------------------------- analyze
def analyze(run_dir, repo_root, run_id):
    it = Items()
    stages = read_stage_statuses(run_dir)
    ev = lambda rel: f"ci/logs/{run_id}/{rel}"

    expected_rows = read_csv(os.path.join(repo_root, "ci/batch/expected-failures.csv"))
    expected_ids = [r["case_id"] for r in expected_rows if r.get("case_id")]

    def is_expected(name_or_subject):
        # Match both the raw case id and its .spec-stripped stem — Go test
        # names carry the stem ("TestPort_IsolationSuite/deadlock-parallel"),
        # not the ".spec" file name.
        for eid in expected_ids:
            if eid in name_or_subject or eid.removesuffix(".spec") in name_or_subject:
                return eid
        return None

    # ---- preflight / build
    if stages.get("preflight", {}).get("status", "").startswith("fail"):
        it.add_regression(
            "build", "make build failed in preflight",
            "make build", ev("preflight/build.log"),
        )

    # ---- units / race / jit (package-level)
    for stage, repro_tpl in (
        ("units", "go test -timeout 10m ./{pkg}/"),
        # 45m matches the nightly's real RACE_TIMEOUT (ci/batch/stages/stage-race.sh
        # NIGHTLY_RACE_TIMEOUT default); a stale 15m literal here misled two
        # triage rounds into thinking the gate had a tighter budget than it does
        # (AI-20260815-011722-001 / AI-20260816-005117-001).
        ("race", "go test -race -timeout 45m ./{pkg}/"),
        ("jit", "scripts/jit-gate.sh"),
    ):
        st = stages.get(stage, {}).get("status", "")
        if not st.startswith("fail"):
            continue
        log = read_file(os.path.join(run_dir, stage, "go-test.log"))
        fail_blocks = [(pkg, text) for pkg, status, text in split_go_test_pkg_blocks(log) if status == "FAIL"]
        if not fail_blocks:
            # No attributable per-package FAIL summary line at all (e.g. the
            # whole run died before any package finished) — fall back to the
            # coarse whole-log signal.
            if looks_resource_killed(log):
                it.resource_kills.append({"stage": stage, "evidence": ev(f"{stage}/go-test.log")})
            else:
                it.add_regression(
                    f"{stage}/suite",
                    f"{stage} suite failed with no parseable per-package cause",
                    f"see {stage} stage command in ci/batch/stages/stage-{stage}.sh",
                    ev(f"{stage}/go-test.log"),
                )
            continue
        # A package that never COMPILED says nothing about the code, and one
        # broken file fails every package that imports it — run 20260813-005117
        # emitted 8 separate "regression" items (5 cmd/*, executor, initdb, wal)
        # from a single `undefined: pgDateTimeKeywords`, while `units` had
        # PASSED 53 s earlier on the same sha with dirty=62. The testport lane
        # grew this collapse on 2026-08-06 (see tp_unattributable below); the
        # units/race lane never did — a sibling-path divergence, so the same
        # phantom-item class kept recurring here.
        build_failed = []
        for pkg, text in fail_blocks[:10]:
            rel = pkg.split("github.com/goopg/goopg/")[-1]
            if "[build failed]" in text:
                build_failed.append(rel)
                continue
            if looks_resource_killed(text) and "--- FAIL" not in text:
                it.resource_kills.append({"stage": stage, "pkg": rel, "evidence": ev(f"{stage}/go-test.log")})
                continue
            it.add_regression(
                f"{stage}/{rel}",
                f"{stage} suite failed in package {pkg}",
                repro_tpl.format(pkg=rel),
                ev(f"{stage}/go-test.log"),
            )
        if build_failed:
            # Prefer the compiler's `file.go:L:C: msg` over the `# <pkg>` header
            # build_error_line() anchors on — the message is what triage needs
            # to tell a real break from a mid-run edit without opening the log.
            err = ""
            boundary = build_error_line(log)
            if boundary is not None:
                lines = log.splitlines()
                err = next((ln.strip() for ln in lines[boundary:boundary + 5]
                            if GO_COMPILE_ERR_RE.search(ln)), lines[boundary].strip())
            it.build_kills.append({
                "kind": "infra",
                "subject": f"{stage}/build-broke-mid-stage",
                "what": (f"{len(build_failed)} package(s) in the {stage} stage failed to COMPILE, "
                         f"so they never ran and are NOT regressions "
                         f"({', '.join(build_failed[:6])}"
                         f"{', …' if len(build_failed) > 6 else ''})"
                         + (f"; first build error: {err}" if err else "")
                         + f"; {tree_drift_cause(run_dir, stage)}"),
                "repro": "go build ./... at the run's recorded sha (clean sha ⇒ nothing to fix in the code)",
                "evidence": ev(f"{stage}/go-test.log"),
            })

    # ---- testport
    tp_log = read_file(os.path.join(run_dir, "testport", "go-test.log"))
    tp_results, tp_skip_reasons, tp_failed_pkgs = parse_go_test(tp_log)
    tp_status = stages.get("testport", {}).get("status", "")
    if tp_status.startswith("fail") and looks_resource_killed(tp_log) and "--- FAIL" not in tp_log:
        it.resource_kills.append({"stage": "testport", "evidence": ev("testport/go-test.log")})
    # Compile failure ("FAIL <pkg> [build failed]") has no --- FAIL lines.
    if tp_status.startswith("fail") and "[build failed]" in tp_log:
        it.add_regression(
            "testport/build",
            "internal/testport failed to COMPILE — the whole oracle suite did not run",
            "go vet ./internal/testport/ && go test -run xxx ./internal/testport/",
            ev("testport/go-test.log"),
        )

    # A shard's -timeout panic (stage-testport.sh runs four shards).
    for budget, running in go_test_timeouts(tp_log):
        who = ", ".join(running) if running else "an unnamed test"
        first = running[0] if running else "TestPort_"
        it.add_regression(
            "testport/timeout",
            f"go test -timeout {budget} expired while {who} was running — "
            "the tests after it in that shard never started",
            f"go test -v -run '^{first}$' ./internal/testport/",
            ev("testport/go-test.log"),
        )

    # Per-test results.csv (doc 04 §A layout).
    if tp_results:
        try:
            with open(os.path.join(run_dir, "testport", "results.csv"), "w") as f:
                f.write("name,status,elapsed_s\n")
                for name in sorted(tp_results):
                    s, el = tp_results[name]
                    f.write(f"{name},{s},{el}\n")
        except OSError:
            pass

    # Mid-run build break (see build_error_line): collapse every test that
    # failed at or after the boundary into ONE item. Pre-2026-08-06 these
    # arrived as N separate "regression" action items — 14 of them in run
    # 20260806-011323, from one `traceFailed undefined` — and a later loop's
    # triage had to re-derive the single cause by reading the evidence log.
    # The 8 pg_dump* victims never even carried the compiler text: their
    # fixtures start a cluster from the freshly built binary, so the same break
    # surfaced as "start failed; process exited early".
    tp_build_boundary = build_error_line(tp_log)
    tp_fail_lines = top_fail_lines(tp_log)
    tp_unattributable = []

    top_fails = sorted(
        n for n, s in tp_results.items() if s[0] == "FAIL" and "/" not in n
    )
    for name in top_fails:
        subj = f"testport/{name}"
        if tp_build_boundary is not None and tp_fail_lines.get(name, -1) >= tp_build_boundary:
            tp_unattributable.append(name)
            continue
        exp = is_expected(name)
        subfails = sorted(n for n, s in tp_results.items() if s[0] == "FAIL" and n.startswith(name + "/"))
        what = f"testport {name} FAILed"
        if subfails:
            what += " (subtests: " + ", ".join(s.split("/", 1)[1] for s in subfails[:8]) + ")"
        if exp:
            it.known_fails.append({"subject": subj, "case_id": exp, "what": what})
        else:
            it.add_regression(subj, what, f"go test -v -run '^{name}$' ./internal/testport/", ev("testport/go-test.log"))

    if tp_unattributable:
        # Attribute the break to a tree change when the stage stamps prove one,
        # rather than inferring it — meta.json has recorded `dirty=<n>` since
        # the batch existed and nothing ever acted on it.
        cause = tree_drift_cause(run_dir, "testport")
        it.build_kills.append({
            "kind": "infra",
            "subject": "testport/build-broke-mid-stage",
            "what": (f"the goopg build broke DURING the testport stage — {len(tp_unattributable)} "
                     f"test(s) after the break are UNATTRIBUTABLE, not regressions "
                     f"({', '.join(tp_unattributable[:6])}"
                     f"{', …' if len(tp_unattributable) > 6 else ''}); {cause}"),
            "repro": "go build ./... at the run's recorded sha (clean sha ⇒ nothing to fix in the code)",
            "evidence": ev("testport/go-test.log"),
        })

    # regress mismatch-skip join (design 02 §A): a diverging regress case is a
    # t.Skip("deferred: output mismatch...") — join against the consolidated
    # inventory CSV's regress-sql rows.
    baseline = regress_baseline(repo_root)
    # A case whose psql was killed by the per-case deadline reports
    # "deferred: execution timeout: ..." (internal/testport/framework:
    # RationaleExecTimeout). Its output is truncated, so it says nothing about
    # divergence — and because the wedge (orphaned backend / GC-thrashing
    # server) outlives the case, timeouts arrive in cascades: run
    # 20260725-011243 produced 36 of them from `rowtypes` onward, 19 of which
    # were baseline-pass and became 19 separate bogus regressions. Collapse the
    # whole cascade into ONE item naming the first victim, which is the only
    # case worth investigating. (root-0029)
    wedged = []
    case_order = []          # every regress case, in suite execution order
    for name, status in sorted(tp_results.items()):
        if not name.startswith("TestPort_RegressSuite/") or "/" not in name:
            continue
        case = name.split("/", 1)[1]
        reason = tp_skip_reasons.get(name, "") if status[0] == "SKIP" else ""
        # Policy-excluded cases never touch the cluster, so they must not break
        # the contiguity of a wedge run (they interleave alphabetically).
        if "excluded by policy" not in reason:
            case_order.append(case)
        if status[0] != "SKIP":
            continue
        if "execution timeout" in reason:
            wedged.append(case)
            continue
        diverged = (
            "output mismatch" in reason
            or "execution error" in reason
            or "no result returned" in reason
        )
        if diverged and baseline.get(case) == "pass":
            exp = is_expected(case)
            item = {
                "subject": f"regress/{case}",
                "what": f"regress case {case} (baseline pass) diverged: {reason.splitlines()[-1] if reason else 'output mismatch'}",
            }
            if exp:
                it.known_fails.append({**item, "case_id": exp})
            else:
                it.add_regression(
                    item["subject"], item["what"],
                    f"go test -v -run 'TestPort_RegressSuite/{case}' ./internal/testport/",
                    ev("testport/go-test.log"),
                )

    if wedged:
        # Point the repro at the onset of the longest *contiguous* run of
        # timeouts, not merely the first one: an isolated timeout on a genuinely
        # heavy case (aggregates, create_index) says little, whereas the case
        # that starts an unbroken tail is the one that wedged the cluster.
        wedged_set = set(wedged)
        best_start, best_len, run_start, run_len = wedged[0], 1, None, 0
        for case in case_order:
            if case in wedged_set:
                if run_len == 0:
                    run_start = case
                run_len += 1
                if run_len > best_len:
                    best_start, best_len = run_start, run_len
            else:
                run_len = 0
        baseline_pass = [c for c in wedged if baseline.get(c) == "pass"]
        what = (
            f"regress suite wedged: {len(wedged)} case(s) hit the 120s per-case timeout "
            f"({len(baseline_pass)} of them baseline-pass); longest unbroken run is "
            f"{best_len} case(s) from {best_start}. Their output is truncated, so this is "
            "NOT an output divergence — investigate what wedged the cluster at "
            f"{best_start} (orphaned backend holding locks, or GC-thrashing server). "
            f"cases: {', '.join(wedged[:12])}" + (" …" if len(wedged) > 12 else "")
        )
        first = best_start
        it.add_regression(
            "regress/suite-wedge", what,
            f"go test -v -run 'TestPort_RegressSuite/{first}' ./internal/testport/",
            ev("testport/go-test.log"),
        )

    # promotable: an expected-fail case that PASSed
    for eid in expected_ids:
        stem = eid.removesuffix(".spec")
        for name, status in tp_results.items():
            if status[0] == "PASS" and (eid in name or stem in name):
                it.promotable.append({"case_id": eid, "test": name})
                break

    # ---- pgbench (nightly heavy params: s=50 c=100 j=20 T=180 x3 workloads)
    if stages.get("pgbench", {}).get("status", "").startswith("fail"):
        log = read_file(os.path.join(run_dir, "pgbench", "pgbench.log")) + \
              read_file(os.path.join(run_dir, "pgbench", "server.log"))
        if looks_resource_killed(log):
            it.resource_kills.append({"stage": "pgbench", "evidence": ev("pgbench/pgbench.log")})
        else:
            failed = sum(int(m) for m in re.findall(r"number of failed transactions: (\d+)", log))
            first_err = next(
                (l.strip() for l in log.splitlines() if "pgbench: error:" in l), ""
            )
            what = f"pgbench nightly stage failed ({failed} failed transactions"
            what += f"; first error: {first_err[:160]})" if first_err else ")"
            it.add_regression(
                "pgbench/nightly", what,
                "REPO_ROOT=$PWD RUN_DIR=$(mktemp -d) bash ci/batch/stages/stage-pgbench.sh  # s=50 c=100 j=20 T=180",
                ev("pgbench/pgbench.log"),
            )

    # ---- tpch
    tpch_repro_note = "# start a server on bench/tpch/runtime_goopg/data (65433, when free) or a copy first — ci/design/05-tpch-stage.md §A (superuser@postgres)"
    tpch_status = stages.get("tpch", {}).get("status", "")
    spot = read_file(os.path.join(run_dir, "tpch", "spotcheck.log"))
    spot_line = next((l for l in spot.splitlines() if l.startswith("SPOTCHECK:")), "")
    if spot_line.startswith("SPOTCHECK: FAIL"):
        it.add_regression(
            "tpch/spotcheck", f"TPC-H spotcheck row-count mismatch ({spot_line})",
            f"tmp/tpch-nightly-runner -port 65433 -db postgres -user <superuser> -queries 12,13 -per-query-timeout 600s   {tpch_repro_note}",
            ev("tpch/spotcheck.log"),
        )

    # Anchors: `structural`/`pinned` rows GATE; `load-dependent` rows (measured
    # on a pre-reload dataset) only produce notes until re-pinned (design 05 §E).
    anchor_rows = read_csv(os.path.join(repo_root, "ci/batch/tpch-row-anchors.csv"))
    anchors = {
        r["query"]: (int(r["rows"]), r.get("kind", "structural"))
        for r in anchor_rows
        if r.get("query") and r.get("rows")
    }
    timings = parse_timings(os.path.join(run_dir, "tpch", "timings.csv"))
    completed = [t for t in timings if t["status"] == "ok"]
    for t in timings:
        q = t["query"]
        repro = (
            f"tmp/tpch-nightly-runner -port 65433 -db postgres -user <superuser> "
            f"-queries {q.lstrip('Q')} -per-query-timeout 1200s   {tpch_repro_note}"
        )
        anchor = anchors.get(q)
        if t["status"] == "ok" and anchor and t["rows"] is not None and t["rows"] != anchor[0]:
            if anchor[1] == "load-dependent":
                it.notes.append(
                    f"tpch {q}: rows={t['rows']} vs pre-reload anchor {anchor[0]} "
                    f"(load-dependent; verify & re-pin in ci/batch/tpch-row-anchors.csv)"
                )
            else:
                it.add_regression(
                    f"tpch/{q}-rows",
                    f"{q} returned {t['rows']} rows, anchor is {anchor[0]} ({anchor[1]}; ci/batch/tpch-row-anchors.csv)",
                    repro, ev("tpch/timings.csv"),
                )
        elif t["status"] == "error":
            it.add_regression(f"tpch/{q}-error", f"{q} errored during the sweep", repro, ev("tpch/run.log"))
        elif t["status"] == "timeout":
            it.add_perf(f"tpch/{q}-timeout", f"{q} hit its per-query budget (57014/cancel)", repro, ev("tpch/run.log"))
        elif t["status"].startswith("not-run"):
            it.add_perf(f"tpch/{q}-not-run", f"{q} not run: total budget exhausted", repro, ev("tpch/timings.csv"))
    total_elapsed = sum(t["elapsed_s"] or 0 for t in timings)
    if len(completed) == len(timings) and timings and total_elapsed > 2 * TPCH_BASELINE_TOTAL_S:
        it.add_perf(
            "tpch/total-time",
            f"sweep total {total_elapsed:.0f}s > 2x baseline ({TPCH_BASELINE_TOTAL_S}s) with all queries completed",
            "see ci/logs/latest/tpch/timings.csv", ev("tpch/timings.csv"),
        )
    # EXPLAIN errors are gating (a query that can't plan can't run — doc 05 §C).
    explain_log = read_file(os.path.join(run_dir, "tpch", "explain-run.log"))
    for m in re.finditer(r"^(Q\S+): ERROR ", explain_log, re.M):
        it.add_regression(
            f"tpch/{m.group(1)}-explain",
            f"EXPLAIN {m.group(1)} errored during the plan-capture pass",
            f"tmp/tpch-nightly-runner -port 65433 -db postgres -user <superuser> -queries {m.group(1).lstrip('Q').split('-')[0].rstrip('ab')} -explain -per-query-timeout 60s   {tpch_repro_note}",
            ev("tpch/explain-run.log"),
        )

    if tpch_status in ("fail(startup)", "fail(probe)", "fail(build)"):
        it.add_regression(
            "tpch/stage", f"tpch stage failed before queries ran ({tpch_status})",
            "bash ci/batch/stages/stage-tpch.sh (with RUN_DIR/REPO_ROOT set; see stage.log)",
            ev("tpch/stage.log"),
        )
    # tpch resource-kill: a kill signature in the stage/server logs with a
    # failed status is host/cgroup OOM, not a product regression (doc 03 §C).
    if tpch_status.startswith("fail"):
        tpch_all_logs = "".join(
            read_file(os.path.join(run_dir, "tpch", f))
            for f in ("stage.log", "server.log", "run.log")
        )
        if looks_resource_killed(tpch_all_logs):
            it.resource_kills.append({"stage": "tpch", "evidence": ev("tpch/server.log")})

    # ---- tpcds
    tpcds_status = stages.get("tpcds", {}).get("status", "")
    if tpcds_status.startswith("fail(spotcheck)"):
        it.add_regression(
            "tpcds/spotcheck", "TPC-DS spotcheck row-count mismatch (Q3=31, Q98=2531)",
            "psql -h 127.0.0.1 -p 65435 -U postgres -d postgres -f bench/tpcds/runtime_goopg/tpcds-data/queries/query3.sql",
            ev("tpcds/run.log"),
        )

    anchor_rows_tpcds = read_csv(os.path.join(repo_root, "ci/batch/tpcds-row-anchors.csv"))
    # tpcds-row-anchors.csv's column is "expected_rows" (tpch's is "rows").
    anchors_tpcds = {
        r["query"]: (int(r["expected_rows"]), r.get("kind", "pinned"))
        for r in anchor_rows_tpcds
        if r.get("query") and r.get("expected_rows")
    }
    tpcds_timings = parse_timings(os.path.join(run_dir, "tpcds", "timings.csv"))
    for t in tpcds_timings:
        q = t["query"]
        repro = (
            f"psql -h 127.0.0.1 -p 65435 -U postgres -d postgres "
            f"-f bench/tpcds/runtime_goopg/tpcds-data/queries/{q.lower()}.sql"
        )
        anchor = anchors_tpcds.get(q)
        if t["status"] == "ok" and anchor and t["rows"] is not None and t["rows"] != anchor[0]:
            it.add_regression(
                f"tpcds/{q}-rows",
                f"{q} returned {t['rows']} rows, anchor is {anchor[0]} ({anchor[1]})",
                repro, ev("tpcds/timings.csv"),
            )
        elif t["status"] == "error":
            it.add_regression(f"tpcds/{q}-error", f"{q} errored during the sweep", repro, ev("tpcds/run.log"))
        elif t["status"] == "timeout":
            it.add_perf(f"tpcds/{q}-timeout", f"{q} hit its per-query budget (57014/cancel)", repro, ev("tpcds/run.log"))
        elif t["status"].startswith("not-run"):
            it.add_perf(f"tpcds/{q}-not-run", f"{q} not run: total budget exhausted", repro, ev("tpcds/timings.csv"))

    tpcds_all_logs = read_file(os.path.join(run_dir, "tpcds", "run.log")) + "\n" + read_file(os.path.join(run_dir, "tpcds", "server.log"))
    if looks_resource_killed(tpcds_all_logs):
        it.resource_kills.append({"stage": "tpcds", "evidence": ev("tpcds/server.log")})

    # ---- skips / plan-drift notes
    for name, stg in sorted(stages.items()):
        if stg["status"].startswith("skip"):
            it.notes.append(f"stage {name}: {stg['status']}")
    plan_log = read_file(os.path.join(run_dir, "tpch", "plan-gate.log"))
    if plan_log and re.search(r"differs|mismatch|changed", plan_log, re.I):
        it.notes.append("plan-drift: structural plan diff vs take2-p0-20260903 reported differences (informational; see tpch/plan-gate.log)")

    # must-pass presence check (warning only): port/yes rows whose pinned Go
    # func never appeared in the testport log. Aggregated to one note so a
    # partial run (NIGHTLY_STAGES subset / early abort) doesn't flood notices.
    if tp_results:
        missing = []
        for r in read_csv(os.path.join(repo_root, "docs/test-port/postgres-oracle-target-inventory.csv")):
            if r.get("status") == "port" and r.get("pass_required") == "yes":
                funcs = re.findall(r"Test(?:Port|E2E)_\w+", r.get("rationale", ""))
                if funcs and not any(f in tp_results for f in funcs):
                    missing.append(f"{r.get('id')}:{funcs[0]}")
        if missing:
            head = ", ".join(missing[:5])
            more = f" (+{len(missing) - 5} more)" if len(missing) > 5 else ""
            it.notes.append(
                f"must-pass presence warning: {len(missing)} port/yes rows' funcs "
                f"not found in testport output — {head}{more} "
                f"(expected on partial NIGHTLY_STAGES runs; investigate on a full run)"
            )

    # ---- CATCH-ALL: a failed stage must never vanish from the verdict.
    # If a stage reports fail* but nothing above produced an item for it
    # (compile failure, -timeout panic, script death before logs), add a
    # generic regression so the batch can NEVER go green over a red stage.
    covered = {i2["subject"].split("/")[0] for i2 in it.regressions + it.perf_drastic}
    covered |= {rk["stage"] for rk in it.resource_kills}
    stage_prefixes = {
        "preflight": {"build", "preflight"},
        "units": {"units"},
        "race": {"race"},
        "jit": {"jit"},
        "testport": {"testport", "regress"},
        "pgbench": {"pgbench"},
        "tpch": {"tpch"},
        "tpcds": {"tpcds"},
    }
    for name, stg in stages.items():
        if name == "summary" or not stg["status"].startswith("fail"):
            continue
        if covered & stage_prefixes.get(name, {name}):
            continue
        it.add_regression(
            f"{name}/stage",
            f"stage {name} FAILED ({stg['status']}) with no parseable cause — inspect the stage logs",
            f"bash ci/batch/stages/stage-{name}.sh (REPO_ROOT/RUN_DIR set; see ci/logs/<run>/{name}/)",
            ev(f"{name}/stage.log"),
        )

    # ---- extras for the summary schema / env-drift
    pg_log = read_file(os.path.join(run_dir, "pgbench", "pgbench.log"))
    tp_skips_top = sorted(n for n, s in tp_results.items() if s[0] == "SKIP" and "/" not in n)
    extra = {
        "testport_counts": {
            "pass": sum(1 for s in tp_results.values() if s[0] == "PASS"),
            "fail": sum(1 for s in tp_results.values() if s[0] == "FAIL"),
            "skip": sum(1 for s in tp_results.values() if s[0] == "SKIP"),
        } if tp_results else None,
        "testport_skips_top": tp_skips_top,
        "pgbench_failed_txns": sum(
            int(m) for m in re.findall(r"number of failed transactions: (\d+)", pg_log)
        ) if pg_log else None,
        "tpch_timeouts": sum(1 for t in timings if t["status"] == "timeout"),
        "tpch_not_run": sum(1 for t in timings if t["status"].startswith("not-run")),
        "tpcds_timeouts": sum(1 for t in tpcds_timings if t["status"] == "timeout"),
        "tpcds_not_run": sum(1 for t in tpcds_timings if t["status"].startswith("not-run")),
        "tpcds_ok": sum(1 for t in tpcds_timings if t["status"] == "ok"),
    }
    return it, stages, timings, tpcds_timings, spot_line, extra


# --------------------------------------------------------------------- outputs
def load_prev(logs_dir, run_id):
    """Previous run's summary.json (for first-seen) — newest run dir < run_id.

    Tolerates a corrupt/truncated previous summary (SIGKILL mid-dump) — a bad
    prior night must not break every subsequent summarize.
    """
    try:
        runs = sorted(
            d for d in os.listdir(logs_dir)
            if re.match(r"^\d{8}-\d{6}$", d) and d < run_id
        )
        if runs:
            return json.loads(read_file(os.path.join(logs_dir, runs[-1], "summary.json")) or "{}")
    except (OSError, ValueError):
        pass
    return {}


def prev_inconclusive(logs_dir):
    lines = read_file(os.path.join(logs_dir, "history.jsonl")).strip().splitlines()
    if not lines:
        return False
    try:
        return json.loads(lines[-1]).get("status") == "inconclusive"
    except json.JSONDecodeError:
        return False


STAGE_ORDER = ("preflight", "units", "race", "jit", "testport", "pgbench", "tpch", "tpcds", "summary")


def stage_table(stages):
    """The stages that ran, as the lines of a Markdown table: the known ones in
    their order, then any other, so that a new stage is never left out."""
    lines = ["| stage | status | elapsed_s |", "|-------|--------|----------:|"]
    for name in [n for n in STAGE_ORDER if n in stages] + sorted(set(stages) - set(STAGE_ORDER)):
        s = stages[name]
        lines.append(f"| {name} | {s['status']} | {s['elapsed_s'] if s['elapsed_s'] is not None else ''} |")
    return lines


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--run-dir", required=True)
    ap.add_argument("--repo-root", required=True)
    args = ap.parse_args()
    run_dir = os.path.abspath(args.run_dir)
    repo_root = os.path.abspath(args.repo_root)
    logs_dir = os.path.dirname(run_dir)
    run_id = os.path.basename(run_dir)
    try:
        meta = json.loads(read_file(os.path.join(run_dir, "meta.json")) or "{}")
    except ValueError:
        meta = {}
    now = datetime.now(timezone.utc).astimezone().isoformat(timespec="seconds")

    it, stages, timings, tpcds_timings, spot_line, extra = analyze(run_dir, repo_root, run_id)

    gating = it.regressions + it.perf_drastic
    if gating:
        status = "fail"
    elif it.resource_kills or it.build_kills:
        # A build that broke mid-run says nothing about the code (the recorded
        # sha builds clean); like a resource kill it makes the run unreadable,
        # not red. It must NOT be gating, or every night that overlaps an
        # active Ralph loop reports a regression the tree does not have.
        status = "inconclusive"
    else:
        status = "pass"

    # [investigate] on 2 consecutive inconclusive runs (design 07 §A)
    investigate = status == "inconclusive" and prev_inconclusive(logs_dir)

    prev = load_prev(logs_dir, run_id)
    prev_subjects = {
        i.get("subject") for i in prev.get("regressions", []) + prev.get("perf_drastic", [])
    }

    # env-drift: testport top-level tests newly skipped vs the previous run
    # (a tool that was present last night has gone missing — informational).
    prev_skips = set(prev.get("testport_skips_top") or [])
    if prev_skips and extra["testport_skips_top"]:
        for name in extra["testport_skips_top"]:
            if name not in prev_skips:
                it.notes.append(f"env-drift: {name} newly SKIPPED (was not skipped in the previous run)")

    # ---- summary.json
    spot_m = re.search(r"q12=(\d+) q13=(\d+)", spot_line or "")
    total_s = round(sum(t["elapsed_s"] or 0 for t in timings), 1)
    summary = {
        "run_id": run_id,
        "sha": meta.get("sha", "unknown"),
        "dirty_files": meta.get("dirty_files", 0),
        "generated": now,
        "status": status,
        "stages": stages,
        "regressions": it.regressions,
        "perf_drastic": it.perf_drastic,
        "resource_kills": it.resource_kills,
        "build_kills": it.build_kills,
        "known_fails": it.known_fails,
        "promotable": it.promotable,
        "notes": it.notes,
        "testport_counts": extra["testport_counts"],
        "testport_skips_top": extra["testport_skips_top"],
        "pgbench_failed_txns": extra["pgbench_failed_txns"],
        "tpch": {
            "spotcheck": spot_line,
            "q12": int(spot_m.group(1)) if spot_m else None,
            "q13": int(spot_m.group(2)) if spot_m else None,
            "completed": sum(1 for t in timings if t["status"] == "ok"),
            "of": len(timings),
            "timeouts": extra["tpch_timeouts"],
            "not_run": extra["tpch_not_run"],
            "total_s": total_s,
            "total_vs_baseline": round(total_s / TPCH_BASELINE_TOTAL_S, 2) if timings else None,
        },
        "tpcds": {
            "completed": sum(1 for t in tpcds_timings if t["status"] == "ok"),
            "of": len(tpcds_timings),
            "timeouts": extra["tpcds_timeouts"],
            "not_run": extra["tpcds_not_run"],
        },
    }
    with open(os.path.join(run_dir, "summary.json"), "w") as f:
        json.dump(summary, f, indent=1)

    # ---- summary.md
    md = [f"# Nightly run {run_id} — **{status.upper()}**", ""]
    md.append(f"sha `{summary['sha'][:12]}` dirty={summary['dirty_files']} generated {now}")
    md.append("")
    md += stage_table(stages)
    for title, rows in (
        ("Regressions", it.regressions),
        ("Perf-drastic", it.perf_drastic),
    ):
        md.append("")
        md.append(f"## {title} ({len(rows)})")
        for r in rows:
            md.append(f"- **{r['subject']}** — {r['what']}  \n  repro: `{r['repro']}`  \n  evidence: {r['evidence']}")
        if not rows:
            md.append("- none")
    if timings:
        md.append("")
        md.append("## TPC-H timings")
        md.append("| query | elapsed_s | rows | status |")
        md.append("|-------|----------:|-----:|--------|")
        for t in timings:
            md.append(
                f"| {t['query']} | {t['elapsed_s'] if t['elapsed_s'] is not None else ''} "
                f"| {t['rows'] if t['rows'] is not None else ''} | {t['status']} |"
            )
    if tpcds_timings:
        md.append("")
        md.append("## TPC-DS timings")
        md.append("| query | elapsed_s | rows | status |")
        md.append("|-------|----------:|-----:|--------|")
        for t in tpcds_timings:
            md.append(
                f"| {t['query']} | {t['elapsed_s'] if t['elapsed_s'] is not None else ''} "
                f"| {t['rows'] if t['rows'] is not None else ''} | {t['status']} |"
            )
    for title, rows, render in (
        ("Promotable", it.promotable, lambda r: f"- {r['case_id']} PASSED ({r['test']}) — consider promotion (ci/design/02 §D)"),
        ("Known-fails hit", it.known_fails, lambda r: f"- {r['subject']} ({r.get('case_id','')})"),
        ("Resource kills", it.resource_kills, lambda r: f"- stage {r['stage']}{(' pkg=' + r['pkg']) if r.get('pkg') else ''} — check cgroup OOM via dmesg/journalctl (design 03 §C); {r['evidence']}"),
        ("Build broke mid-run", it.build_kills, lambda r: f"- **{r['subject']}** — {r['what']}  \n  evidence: {r['evidence']}"),
        ("Notes", it.notes, lambda r: f"- {r}"),
    ):
        if rows:
            md.append("")
            md.append(f"## {title}")
            md.extend(render(r) for r in rows)
    with open(os.path.join(run_dir, "summary.md"), "w") as f:
        f.write("\n".join(md) + "\n")

    # ---- action-items.md (stable path; design 07 §A)
    # build_kills ride in action-items.md (the harness defect is real and worth
    # fixing) but are NOT in `gating`, so they cannot turn the run red.
    items = gating + it.build_kills
    ai = [
        "# NIGHTLY ACTION ITEMS — generated by ci/batch, DO NOT EDIT",
        f"run: {run_id}   sha: {summary['sha'][:12]}   status: {status}",
        f"generated: {now}",
        f"items: {len(items) + (1 if investigate else 0)}",
        "",
    ]
    seq = 0
    for r in items:
        seq += 1
        first_seen = "(new tonight)" if r["subject"] not in prev_subjects else "(also failed in the previous run)"
        ai += [
            f"## AI-{run_id}-{seq:03d}  [{r['kind']}] {r['subject']}",
            f"- subject: {r['subject']}",
            f"- what: {r['what']}",
            f"- repro: {r['repro']}",
            f"- evidence: {r['evidence']}",
            f"- first-seen: {run_id[:8]} {first_seen}",
            "",
        ]
    if investigate:
        seq += 1
        ai += [
            f"## AI-{run_id}-{seq:03d}  [investigate] batch/resource-kill-streak",
            "- subject: batch/resource-kill-streak",
            "- what: 2 consecutive inconclusive runs (resource kills) — lower batch caps or move NIGHTLY_FIRE_HOUR (ci/design/03 §C, 06 §E)",
            "- repro: check dmesg / journalctl --user for cgroup OOM events in the run windows",
            f"- evidence: ci/logs/{run_id}/summary.json + ci/logs/history.jsonl",
            "",
        ]
    notices = []
    for r in it.promotable:
        notices.append(f"- promotable: {r['case_id']} PASSED ({r['test']}) — consider promotion per ci/design/02-test-selection.md §D")
    for n in it.notes:
        notices.append(f"- {n}")
    if notices:
        ai += ["# NON-BLOCKING NOTICES (no action required; harvest opportunistically)"] + notices + [""]
    with open(os.path.join(logs_dir, "action-items.md"), "w") as f:
        f.write("\n".join(ai) + "\n")

    # ---- history.jsonl
    hist = {
        "run_id": run_id,
        "sha": summary["sha"],
        "status": status,
        "regressions": len(it.regressions),
        "perf_drastic": len(it.perf_drastic),
        "build_kills": len(it.build_kills),
        "stages": {k: v["status"] for k, v in stages.items()},
        "durations": {k: v["elapsed_s"] for k, v in stages.items()},
    }
    with open(os.path.join(logs_dir, "history.jsonl"), "a") as f:
        f.write(json.dumps(hist) + "\n")

    print(f"STATUS={status} regressions={len(it.regressions)} perf_drastic={len(it.perf_drastic)} "
          f"resource_kills={len(it.resource_kills)} build_kills={len(it.build_kills)} "
          f"promotable={len(it.promotable)}")
    sys.exit(0 if status == "pass" else (3 if status == "inconclusive" else 2))


if __name__ == "__main__":
    main()
