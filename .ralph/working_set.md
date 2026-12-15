# Working Set — loop end 2026-12-15 (M0149-0128 [x])

- Task: M0149-0128 done (banner item 0: the last of the data loss list).
- Files: executor/sys_pg_database.go (RenamePgDatabaseCatalogRow);
  postmaster/database_ddl.go (renameDatabase);
  testport/database_rename_restart_test.go.
- Findings: the rename changed only the registry; the pg_database row kept the
  old name, so startup and a PG standby saw it.
- Next step: re-read the banner. The data loss list is done; next is the
  "Wrong results" list, starting with M0149-0001h1a75 (AT TIME ZONE loses the
  date). Reproduce first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049 (S2); owner action M0146-0162c.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: background tasks are stopped after about 55 minutes and take the
  servers they started with them.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0128.
- In-flight: none.
