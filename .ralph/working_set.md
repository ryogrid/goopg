# Working Set — loop end 2026-12-16 ("A CREATE TABLE inside a rolled-back savepoint survives" [x])

- Task: the savepoint CREATE TABLE item (banner item 0, "Wrong results" list)
  — already fixed by M0149-0001h1a25; this loop added the focused port test.
- Files: testport/savepoint_create_table_test.go (no engine change).
- Next free id: M0150-0064.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0146-0238.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out
  intermittently (use --case-timeout 600).
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: new port test (PG + goopg arms) PASS; test-only commit, so no
  engine gates apply.
- In-flight: none.
