# Working Set — loop end 2026-12-13 (P0-E26 [x])

- Task: P0-E26 done (banner item 0, data loss list). Nothing half-finished.
- Files: initdb/{catalog_heap_reload,open}.go; catalog/{catalog,codec}.go;
  executor/{operators_ddl,pg18_user_catalog_rows,drop_type_dependents}.go.
- Key symbols: scanUserCompositeTypes, compositeFieldsFromCatalog,
  ReplaceCompositeTypes, resyncCompositeCatalogRows, foundInDB.
- Findings: a running standby ignores ALTER / DROP / RENAME of a table it
  knows (TryRegisterUserTable is a no-op, M0150-0022); regress polymorphism and
  plpgsql vary between runs; the sf025 total varies 58-76 s on one build.
- Next step: banner item 0, P0-E32 (ADD COLUMN ... DEFAULT <const> loses
  attmissingval in a restart, old rows read NULL). First check whether the
  ALTER path writes attmissingval into the pg_attribute heap row, then read it
  back in loadUserTablesFromHeapForDBMode. M0150-0015 (enum default leaves old
  rows NULL) is in the same code.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0027 (S2); owner action M0146-0162c.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of P0-E26.
- In-flight: none.
