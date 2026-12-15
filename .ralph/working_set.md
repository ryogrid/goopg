# Working Set — loop end 2026-12-16 (M0149-0103 [x])

- Task: M0149-0103 (banner item 0, "Wrong results" list) — ROLLBACK TO
  kept a released child savepoint's rows; already fixed by 794414ffc
  (M0149-0001h1a25), found by git bisect. This loop added the port test.
- Files: testport/savepoint_released_child_test.go (no engine change).
- Findings: bisect script tmp/h103/bisect.sh (custom terms broken/fixed;
  exit 0 = bug present). Old commits predate pgAndGoopg, so probe old
  binaries directly rather than copying new tests in.
- Next free id: M0150-0079.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0150-0001.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Never cd into postgres/.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: new port test (PG + goopg arms) PASS; test-only commit, so no
  engine gates apply.
- In-flight: none.
