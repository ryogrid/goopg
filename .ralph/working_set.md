# Working Set — loop end 2026-12-16 (M0149-0099 [x])

- Task: M0149-0099 (banner item 0, "Wrong results" list) — range columns
  reloaded as text after a restart.
- Files: catalog/range_types.go (new: range OID tables,
  BuiltinRangeTypeAlign), catalog/codec.go (TypeNameToOID, OIDToTypeName,
  ArrayOIDForBase, BaseOIDForArray fallbacks), executor/
  pg18_user_catalog_rows.go (userTypeAttrsForOID ranges),
  testport/range_column_restart_test.go, regress inventory (rangetypes
  444→437). Design: docs/design/0100-0149/m0149-0099-range-column-oids.md.
- Findings: type_sanity is order-dependent (runs after rangetypes in the
  inventory run); its attalign check needed the physical attributes too.
- Filed: M0150-0078 (upper() of range; pg_typeof of range array). Next free
  id: M0150-0079.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0103.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062, -0073 (S2); owner
  action M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes;
  join (timeouts, row order M0150-0065). Never cd into postgres/. Escape `|`
  in ledger/README table cells (ledger is append-only).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (baseline
  tmp/arm-h99.txt) — all PASS; out of fire-set scope.
- In-flight: none.
