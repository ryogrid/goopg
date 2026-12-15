# Working Set — loop end 2026-12-16 (M0150-0001 [x])

- Task: M0150-0001 (banner item 0, last "Wrong results" item) — partitioned
  and inheritance tables in a database made by CREATE DATABASE.
- Files: catalog/catalog.go (five routing lookups take dbOid),
  executor/operators_storage.go (routing, DML leaves, vanished-child check),
  executor/operators_ddl.go + _ddl_partition.go + _fk.go + _merge.go +
  _analyze.go, optimizer/planner.go + relsize.go + remove_self_joins.go
  (child lookups pass NamespaceDBOid(table.DBOid)),
  testport/partition_created_db_test.go. Design:
  docs/design/0150-0199/m0150-0001-partitions-created-db.md.
- Findings: CREATE DATABASE copies template tables with the same OIDs, so
  never search all databases by OID; pass the table's own database.
- Filed: M0150-0079 (regclass output in a created db prints the OID). Next
  free id: M0150-0080.
- Next step: re-read the banner. The "Wrong results" list is now done; next
  is the "Valid statements rejected" list: P0-E16.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Never cd into postgres/.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (baseline
  tmp/arm-m1.txt), fire set (99/99, no change) — all PASS.
- In-flight: none.
