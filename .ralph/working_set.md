# Working Set — loop end 2026-12-15 (M0149-0122 [x])

- Task: M0149-0122 done (banner item 0, data loss list). Nothing half-finished.
- Files: nodes/table_qual.go and executor/sys_pg_policy.go (new);
  executor/{operators_ddl,operators_cluster,sys_pg_rewrite,
  sys_catalog_index_generic}.go; catalog/{codec,catalog}.go; initdb/{open,
  catalog_heap_reload}.go; grammar/goopg_ext.y, parser/{adapter,ast}.go.
- Key symbols: EncodeTableQual, DecodeTableQual, writePolicyRow,
  stampPolicyRowsOfTable, reloadPoliciesFromHeap, PolicyExprSQL.
- Findings: the clustering index, the row security flags and the policies were
  lost at a restart, and the apply worker then wrote into tables it must
  refuse (checked with the fix switched off).
- Rule: a PG node parses pg_policy expressions when it opens the table, so SQL
  text there breaks the table on a PG standby. Always store a node tree.
- Filed: M0150-0047 (S2: after a rolled-back DDL statement catalog rows, even
  whole tables, vanish on a PG standby; HEAP_XMAX_COMMITTED is set too early).
- Next step: banner item 0, M0149-0124. Read its entry and reproduce first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047 (S2); owner action M0146-0162c. Most
  urgent: -0047, -0033, -0044, -0042, -0040, -0037, -0015, -0046.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: the nightly batch runs about 01:15 to 04:00; the acceptance arm and the
  sf025 sweep refuse to run during it.
- Regress counts in the inventory can be stale: measure the previous commit
  before claiming a movement.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0122.
- In-flight: none.
