# Working Set — loop end 2026-12-14 (M0146-0160 [x])

- Task: M0146-0160 done (banner item 0, data loss list). Nothing half-finished.
- Files: initdb/{catalog_heap_reload,open}.go; executor/sys_pg_*.go,
  operators_ddl.go; catalog/catalog.go.
- Key symbols: forEachCatalogDB, forEachUserDatabase, clusterWideObjectRel,
  InMemory.CatalogRowDB, dropSequenceRelation, tableCatalogHeapDBOid.
- Findings: objects of older binaries for another database stay in postgres;
  triggers and comments are never stored (M0150-0033); CREATE DATABASE TEMPLATE
  copies tables only (M0150-0032).
- Next step: banner item 0, M0146-0205. Read its entry in fix_plan first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0029, -0031 to -0034 (S2); owner action
  M0146-0162c. Most urgent: -0033 (triggers lost at a restart), -0015
  (ADD COLUMN default leaves old rows NULL), -0022, -0032.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0146-0160.
- In-flight: none.
