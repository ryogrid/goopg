# Working Set — loop end 2026-12-16 (M0149-0001h1a46 [x])

- Task: M0149-0001h1a46 (banner item 0, "Wrong results" list) — array
  element typmods and CREATE TABLE AS column typmods.
- Files: executor/codec_array.go (applyArrayElemTypmod,
  coerceArrayTextTypmod), executor/operators_storage.go (array arm of the
  per-column coercion stage), executor/operators_ddl.go (ctasColumnTypmod),
  testport/array_ctas_typmod_test.go, regress inventory CSV + coverage doc
  (arrays 749→748). Design:
  docs/design/0100-0149/m0149-0001h1a46-array-ctas-typmods.md.
- Key symbols: encodeArrayValuePGCtx, applyArrayElemTypmod,
  coerceArrayTextTypmod, execCreateTableAs, ctasColumnTypmod.
- Filed: M0150-0071 (CTAS loses time precision / interval qualifiers);
  M0150-0066 gained the `varchar(5)[]` cast note. Next free id: M0150-0072.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a49.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Nightly: AI-20261216-005754-001/-003 filed in M-NIGHTLY, -002 on
  M0149-0041d (all item 10).
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats, rowtypes
  (438/440); join (timeouts, row order M0150-0065). Run regress A/B HEAD and
  new sequentially (port lock). Commit only the regress coverage doc, never
  the foreign-modified isolation coverage doc.
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (baseline
  tmp/arm-h1a46.txt) — all PASS; out of fire-set scope.
- In-flight: none.
