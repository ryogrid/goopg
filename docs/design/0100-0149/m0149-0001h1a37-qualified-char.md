# A qualified `char` is the one-byte `"char"` type (M0149-0001h1a37)

Status: done 2026-12-16.

## Problem

`'a'::pg_catalog."char"`, `'a'::pg_catalog.char` and
`cast('a' as pg_catalog."char")` all typed as `character` on goopg; PG 18.3
says `"char"`. The values were wrong too:

- `octet_length('é'::pg_catalog."char"::text)` was 2 instead of 4.
- `create table t (c pg_catalog."char")` stored `character` with atttypmod 5,
  where PG stores `"char"` with -1.
- The column label was `bpchar` instead of `char`.

goopg also accepted a typmod on the one-byte type (`'abc'::"char"(3)`,
`create table t (a "char"(2))`) as bpchar(n). PG raises
`type modifier is not allowed for type "char"`.

## Cause

goopg folds the CHAR keyword and the type named `"char"` into one name,
`char`. Downstream, a typmod is the only thing that tells them apart: `char`
with a typmod is bpchar, and without one it is pg_type `"char"` (OID 18). So
the parser stamps the keyword's implicit length 1.

The quoted-identifier test that guards that stamp looked at the first token of
the type name. For `pg_catalog."char"` the first token is the schema, so the
check failed and the qualified name was stamped like the keyword. The column
path (`colTypeOf`) checked quoting but not qualification.

PG's gram.y maps only the keyword CHAR to `SystemTypeName("bpchar")` with
CharacterWithoutLength's typmod 1. A qualified name is a GenericType that
looks up pg_type `char`, and `typenameTypeMod` (parse_type.c) rejects any
typmod for a type without a typmodin.

## Change

`internal/parser`:

- `castTo`, `colTypeOf` and select.go's two `synthesizeBareCharTypmod` callers
  give the implicit length only to an unqualified, unquoted name.
- `rejectOneByteCharTypmod` raises PG's 42601 error (Raw message, at the type
  name) for a typmod on `"char"` or on `pg_catalog`-qualified `char`, in both
  the cast and the column path. Without it, a typmod would turn the one-byte
  type into bpchar(n) downstream.
- `typmodsFor` (cast path) now also stamps the array form `char[]` and the
  CHARACTER spelling, matching what `colTypeOf` already did for columns.
  `'xy'::character` now truncates to `x`, as in PG.
- `figureColnameInternal` names a qualified `char` cast, and a `"char"[]` cast,
  `char`. A label ignores the array tail.

`internal/optimizer/planner.go`: the target-list label check (the
`targetMeta` sibling of `figureColnameInternal`) ignores the array tail too.

## Verification

- `TestPort_QualifiedCharIsTheOneByteType` (PG 18.3 arm) covers:
  - casts, CAST() and pg_typeof;
  - octet_length and values;
  - a table with all four spellings (format_type and values);
  - the column labels;
  - the five typmod errors.

  It fails on HEAD's sources.
- Parser unit tests: `TestQualifiedCharIsTheOneByteType` (AST typmods, column
  typmods, error text) and a new `TestFigureIndexColname` row. Both fail on
  HEAD's sources. The parity goldens do not change.
- Regress against a HEAD binary, 13 cases (arrays, char, collate.icu.utf8,
  create_index, expressions, hash_func, type_sanity, xml, strings, text,
  opr_sanity, rowtypes, test_setup): all unchanged.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm (values identical);
  - TPC-DS fire set (99/99 match, no plan changed).

## Left open

- An array cast of the CHAR keyword still types as `"char"[]`. The planner
  keeps the cast target name `char[]`, which maps to OID 1002, and no
  downstream code knows `bpchar[]`. `char(n)[]` in a cast is a syntax error.
  Filed as M0150-0066.
- `format_type(bpchar, -1)` prints `character`; PG prints `bpchar`
  (M0150-0067).
