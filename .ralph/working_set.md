# Working Set — loop end 2026-12-15 (P0-E28 [x])

- Task: P0-E28 done (banner item 0, "Wrong results" list).
- Files: executor/datum.go (flagNullExtended); executor/operators_join_agg.go
  (nullRow pads with the mark); executor/expr.go (evalRowExpr NULL when all
  fields are marked); optimizer/pathindexonlyneed.go (bare derived alias keeps
  body columns); testport/outer_join_whole_row_test.go.
- Findings: whole-row RowExpr had only a NOT NULL witness; joins pad via
  nullRow; the subquery case also lost columns to narrowing.
- Filed: M0150-0059 (row_to_json missing), -0060 (ctid above a join reads
  NULL), -0061 (composite ORDER BY compares text). Next free id: M0150-0062.
- Next step: re-read the banner; next on the "Wrong results" list is P0-E29.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join times out.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: see the commit message of P0-E28.
- In-flight: none.
