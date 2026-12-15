# Working Set — loop end 2026-12-16 (M0149-0001h1a49 [x])

- Task: M0149-0001h1a49 (banner item 0, "Wrong results" list) — timetz
  AT TIME ZONE '+05' sign; already fixed by M0149-0001h1a75 (b50ee9e91).
  This loop added the focused port test.
- Files: testport/timetz_posix_zone_test.go (no engine change).
- Findings: verified failing at b50ee9e91^ in a detached worktree (copy the
  test in, symlink postgres/local_install; cd back with an absolute path).
- Next free id: M0150-0072.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a78e.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Run regress A/B HEAD and new
  sequentially (port lock).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: new port test (PG + goopg arms) PASS; test-only commit, so no
  engine gates apply.
- In-flight: none.
