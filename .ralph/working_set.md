# Working Set — loop end 2026-12-14 (M0149-0100 [x])

- Task: M0149-0100 done (banner item 0, data loss list). Nothing half-finished.
- Files: executor/{sys_pg_attrdef,operators_ddl}.go; catalog/codec.go
  (AttGenerated); initdb/{open,catalog_heap_reload}.go.
- Key symbols: canonicalAttrdefText, loadColumnDefaultsFromHeap,
  PGAttributeRow.AttGenerated.
- Findings: pg_attrdef had no row for a generated column and the reload ignored
  attgenerated. Not restart problems, filed as M0150-0044: most generation
  expressions store NULL, ADD COLUMN GENERATED and SET / DROP EXPRESSION do
  nothing.
- Next step: banner item 0, M0149-0111 (the physical walsender sends WAL the
  primary has not flushed). Read its entry first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044 (S2); owner action M0146-0162c. Most urgent: -0033
  (triggers lost at a restart), -0044 (generation expressions store NULL), -0042
  (a long value through a bitmap scan is not fetched from TOAST), -0040 (a
  renamed column with a CHECK breaks INSERT), -0037, -0015.
- Nightly: both AI-20261214 items have open tasks.
- Host: the dyigo session keeps the load at 40 to 50 at times; race-gate then
  exceeds internal/executor's 15 min limit.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0100.
- In-flight: none.
