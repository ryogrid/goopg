# Range columns keep their type across a restart (M0149-0099)

Status: done 2026-12-16.

## Problem

`pg_attribute.atttypid` for an int4range, tstzrange (or any built-in range
or multirange) column was 25 (text). The catalog reload rebuilds a column
from atttypid, so after a restart the column was text. A new value was no
longer canonicalised by range_in (`[3,4]` stayed `[3,4]` instead of
`[3,5)`), range operators failed (`a @> 3`: operator does not exist for
text), and pg_typeof said text. A `daterange[]` column was also recorded as
the scalar 3912, and its values were lost on reload.

## Cause

`catalog.TypeNameToOID` had no arm for the range types and fell back to
text. `OIDToTypeName`, `ArrayOIDForBase` and `BaseOIDForArray` had no
range entries either.

## Change

`internal/catalog/range_types.go` holds the built-in range and multirange
type OIDs and their array types, as in pg_type.dat:

- ranges: int4range 3904, numrange 3906, tsrange 3908, tstzrange 3910,
  daterange 3912, int8range 3926;
- multiranges: 4451 and 4532 to 4536;
- arrays: 3905 to 3927 and 6150 to 6157.

`TypeNameToOID` and `OIDToTypeName` fall back to this table, and so do
`ArrayOIDForBase` and `BaseOIDForArray`.

`userTypeAttrsForOID` (pg18_user_catalog_rows.go) gives these OIDs
pg_type's physical attributes:

- varlena, extended storage, no collation;
- typalign 'd' over an 8-byte subtype, 'i' otherwise
  (`catalog.BuiltinRangeTypeAlign`).

That alignment rule is the same `doubleAlignedVarlena` table the codec pads
by, so pg_attribute and the stored tuples agree.

## Verification

- `TestPort_RangeColumnsSurviveRestart` (PG 18.3 arm, restart on both arms)
  covers six range types, a multirange and a range-array column, checking:
  - pg_attribute (atttypid, format_type, attlen, attalign, attstorage,
    attcollation);
  - an insert after the restart (canonicalised);
  - the values;
  - `@>` and pg_typeof.

  It fails on HEAD.
- Regress against a HEAD binary, 12 cases: rangetypes 444→437 (inventory
  updated); multirangetypes, opr_sanity, misc_functions, domain, arrays,
  polymorphism and create_function_sql are unchanged; plpgsql moved within its
  known flake.
- type_sanity: its attalign check against range columns now passes. The
  inventory's measure, which runs after rangetypes, is unchanged at 20; the
  remaining lines are index and TOAST rows.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm.

  Out of the fire set's scope.

## Left open

- `upper()` of a range returns the range, and pg_typeof of a range-array
  column drops the `[]` (M0150-0078). Both happen before a restart too.
- Range values are still stored as their text form, not PG's binary
  RangeType, so a PG server cannot read the heap of a range column (existing
  storage design).
