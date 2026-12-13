# Working Set — loop end 2026-12-13 (P0-E25 [x])

- Task: P0-E25 done (banner item 0, data loss list). Nothing half-finished.
- Files: executor/{user_type_reload,record_in,operators_storage,copy,expr}.go,
  sys_pg_enum.go, sys_pg_constraint.go, pg18_user_catalog_rows.go;
  initdb/{catalog_heap_reload,open}.go.
- Key symbols: reloadUserTypesFromHeap, columnTypeFromCatalog, UserTypeByOID,
  SetDomainBaseOID, stampOwnAndLegacyCatalogRows, enumIn, enumInputType.
- Findings: a type lookup by name without a database picks one at random when
  two databases have that name; regress polymorphism and plpgsql vary between
  runs on every build.
- Next step: banner item 0, P0-E26 (composite types are gone from the registry
  after a restart). Add the composite reload to reloadUserTypesFromHeap;
  UserTypeByOID, columnTypeFromCatalog and SetDomainBaseOID already handle
  kind 'c'. Extend TestPort_UserTypeColumnsSurviveRestart with composites.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013 and
  -0014 to -0019 (S2); owner action M0146-0162c.
- Anomaly: prev-loop check flagged claude_output_2026-12-13_12-23-36; it was a
  billing failure ("Credit balance is too low"), no work was lost.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of P0-E25.
- In-flight: none.
