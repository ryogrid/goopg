# Working Set — loop end 2026-12-14 (M0149-0098 [x])

- Task: M0149-0098 done (banner item 0, data loss list). Nothing half-finished.
- Files: access/nbtree/{pgtuple,pgcompare_types}.go; executor/{pgindex_tuplekey,
  pgindex_btree,pgindex_exprkey,btree_skip,operators_storage,operators_upsert,
  applyworker_lookup}.go.
- Key symbols: insertIndexEntry, openIndexForInsert, indexRowError,
  detoastIndexRow, shortenProbeValues, compressPGIndexValues, IndexRowSizeError.
- Findings: the enum case was already fixed; what remained was every value over
  2704 bytes, stored but missing from its btree index. goopg now compresses as
  index_form_tuple does and raises PG's 54000 for the rest.
- Next step: banner item 0, M0149-0100 (generated columns stop being generated
  after a server restart). Read its entry first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042 (S2); owner action M0146-0162c. Most urgent: -0033 (triggers lost
  at a restart), -0042 (a long value read through a bitmap scan is not fetched
  from TOAST: error or wrong result), -0040 (a renamed column with a CHECK
  breaks INSERT), -0037, -0015.
- Nightly: both AI-20261214 items have open tasks.
- Host: the dyigo session keeps the load at 40 to 50 at times; race-gate then
  exceeds internal/executor's 15 min limit.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0098.
- In-flight: none.
