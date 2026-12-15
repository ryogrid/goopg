# Working Set — loop end 2026-12-16 (M0149-0001h1a37 [x])

- Task: M0149-0001h1a37 (banner item 0, "Wrong results" list) — a qualified
  `char` (pg_catalog."char", pg_catalog.char) is the one-byte "char"; a
  typmod on it raises PG's typenameTypeMod error.
- Files: parser/support.go (castTo, colTypeOf, typmodsFor,
  rejectOneByteCharTypmod), parser/select.go (legacy callers),
  parser/figurecolname.go, optimizer/planner.go (label check), tests
  parser/qualified_char_type_test.go, parser/figurecolname_test.go,
  testport/qualified_char_type_test.go. Design:
  docs/design/0100-0149/m0149-0001h1a37-qualified-char.md.
- Key symbols: castTo, colTypeOf, typmodsFor, rejectOneByteCharTypmod,
  figureColnameInternal, targetMeta.
- Findings: the keyword CHAR and the type "char" share Name "char" and are
  told apart only by a typmod; quoting was checked at the schema token.
- Filed: M0150-0066 (char[] casts type as "char"[]; char(n)[] cast syntax),
  -0067 (format_type(bpchar, -1)), -0068 (pg_typeof of a SQL function
  parameter is unknown), -0069 (CREATE TABLE accepts an unknown column type
  as text). Next free id: M0150-0070.
- Nightly filed this loop: race/cmd/goopg (AI-20261216-005754-001),
  KillSyncRemoteApply (-003) in M-NIGHTLY; KillAsync (-002) appended to
  M0149-0041d.
- Next step: re-read the banner; next on the "Wrong results" list is
  M0149-0001h1a43.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046, -0047, -0049, -0053, -0062 (S2); owner action
  M0146-0162c.
- Flaky regress (same at HEAD): plpgsql, polymorphism, stats; join (timeouts,
  Hash Right Join row order M0150-0065). Run regress A/B HEAD and new
  sequentially (port lock).
- Top-residual: n/a. Skip-rationale: n/a (banner item selected in order).
- Gates run: units, tpch-spotcheck, tpcds-sf025, acceptance arm (baseline
  tmp/arm-h1a37.txt), fire set (99/99, no change) — all PASS; parser
  goldens unchanged.
- In-flight: none.
