# Working Set — loop end 2026-12-15 (P0-E13 [x])

- Task: P0-E13 done (banner item 0, "Wrong results" list).
- Files: executor/expr.go (likeCharLen; matchSQLLikeWalk bytes flag;
  matchSQLLikeBytes for bytea LIKE); executor/like_segments_test.go (new
  signature); testport/like_multibyte_test.go.
- Findings: the LIKE walk advanced by byte for '_' and the '%' retry.
- Lesson: tapnode PG nodes default to SQL_ASCII (bytewise LIKE); pass
  --encoding=UTF8 for encoding-dependent oracles.
- Next free id: M0150-0055.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E14.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out
  intermittently.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E13.
- In-flight: none.
