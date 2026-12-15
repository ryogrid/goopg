# Working Set — loop end 2026-12-16 (M0146-0238 [x])

- Task: M0146-0238 (banner item 0, "Wrong results" list) — ctid above joins,
  windows and semi joins; ctid binds only to relations. Covers M0150-0060.
- Files: optimizer/ctidcolumn.go (new), optimizer/planner.go (ctidColIdx,
  rtableScope.ctid, scan wrap, ctid resolution), optimizer/jointreepullup.go
  (ctidPulled), parser/analyzer/analyzer.go (scopeRelHasCtid),
  testport/ctid_in_joins_test.go. Design:
  docs/design/0100-0149/m0146-0238-ctid-in-joins.md.
- Filed: M0150-0064 (ctid residuals: partitions in joins, DML FROM/USING,
  correlated single scan, virtual catalogs), M0150-0065 (hash join unmatched
  row order nondeterministic). Next free id: M0150-0066.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a37.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out
  intermittently (use --case-timeout 600) and its Hash Right Join row order
  varies (M0150-0065).
- Regress A/B: the runner holds a port lock — run HEAD and new sequentially;
  `pgrep -f <script>` self-matches the waiting shell.
- Host: background tasks are stopped after about 55 minutes.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (24 MATCH,
  baseline tmp/arm-m0238.txt), fire set (99/99, no change) — all PASS.
- In-flight: none.
