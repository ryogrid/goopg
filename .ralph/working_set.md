# Working Set — loop end 2026-12-13 (P0-E32 [x])

- Task: P0-E32 done (banner item 0, data loss list). Nothing half-finished.
- Files: initdb/open.go (loadUserTablesFromHeapForDBMode), catalog/codec.go
  (PGAttributeRow), executor/pg18_user_catalog_rows.go.
- Key symbols: MissingValueFromCatalog, PGAttributeRow.AttHasMissing/MissingVal,
  Column.MissingValue, constDefaultDatum (the narrow part, M0150-0015).
- Findings: regress inherit has been 591, not the pinned 574, since cdb3a4fe5
  (oid::regclass IN ('name') matches nothing, M0150-0029); pin not changed.
- Next step: banner item 0, M0146-0160. Read its entry in fix_plan first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0029 (S2); owner action M0146-0162c. Most urgent:
  -0015 (ADD COLUMN default leaves old rows NULL), -0022, -0028, -0029.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of P0-E32.
- In-flight: none.
