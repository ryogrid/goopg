# Working Set — loop end 2026-12-15 (M0149-0115 [x])

- Task: M0149-0115 done (banner item 0, data loss list). Nothing half-finished.
- Files: catalog/pubsub.go; executor/{publication_views (new), operators,
  operators_pg_get_publication_tables, sys_pg_publication}.go;
  initdb/{replication_views,catalog_heap_reload}.go; postmaster/dispatch.go;
  testport/publication_restart_other_db_test.go.
- Key symbols: PublicationViewRows, publishedRelations,
  AddPublicationMemberRowOIDs.
- Findings: the reported loss was already fixed by M0146-0160. The new test
  (PG 18.3 publisher as the oracle) found that the three publication member
  views mixed all databases and had no row OIDs, so pg_dump failed or lost
  members. Both fixed.
- Filed: M0150-0046 (S2: a renamed table is silently not published until a
  restart). M0150-0001 covers RANGE and HASH too: no INSERT through a
  partitioned table works in a created database.
- Next step: banner item 0, M0149-0117 (a failed DROP SUBSCRIPTION restores the
  subscription without its table sync state). First reproduce it with an
  unreachable publisher.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046 (S2); owner action M0146-0162c. Most urgent:
  -0033, -0044, -0042, -0040, -0037, -0015, -0046.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: the nightly batch runs about 01:15 to 04:00; the acceptance arm and the
  sf025 sweep refuse to run during it. Do the docs meanwhile.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0115.
- In-flight: none.
