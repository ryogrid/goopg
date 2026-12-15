# Subscripts of a multidimensional array (M0149-0001h1a78e)

Status: done 2026-12-16.

## Problem

- `select ('{{1,2},{3,4}}'::int[])[2][1]` returned `}`; PG 18.3 returns 3.
- `(array[array[1,2],array[3,4]])[2]` returned `2}`. PG returns NULL, because
  one subscript on a 2-D array is not an element fetch.
- `pg_typeof` of the fetch was `text`, and arithmetic on it failed.

## Cause

goopg keeps an array value as its text form. Each `[i]` was lowered to a
separate `array_subscript(base, i)`, whose executor arm splits the text one
level deep (`parseTextArrayElems`). So `[2]` produced the text fragment `{3`,
and `[1]` then subscripted that fragment as if it were an array.

PG's transformIndirection builds one SubscriptingRef carrying every subscript
of the list. array_get_element (arrayfuncs.c) reads the element at that
position of an ndim-dimensional array, and returns NULL when the subscript
count differs from ndim or any subscript is outside
`[lbound, lbound+dim-1]`.

## Change

- **Planner** (`resolveExpr`, ArraySubscriptExpr arm): a chain of plain
  subscripts folds into one `array_subscript(base, i1, …, in)`. A slice in the
  chain, or a parenthesized base, ends the fold.
- **Parser**: `subscriptAfter` sets `ArraySubscriptExpr.BaseParenthesized`
  when the token before `[` is `)`. This keeps `(f1[1])[1]` as two separate
  subscripts, which domain.sql needs for an array of domain-over-array values
  (PG: a separate SubscriptingRef on the parenthesized result). The goldens
  gained the field and nothing else.
- **Executor**: `internal/executor/array_multidim.go` adds
  `parseMDArrayText`. It reads any dimensionality, the `[lo:hi]...=` bounds
  decoration, quoted elements and NULL, rejects non-rectangular text, and
  `mdArray.element` returns the element. The `array_subscript` arm takes any
  number of subscripts. With more than one, or over a nested or decorated
  literal, it fetches through this parser. Otherwise it keeps the
  one-dimensional path and its point, oidvector and `name` special cases. The
  element is typed through the planner-stamped element type, as before.
- **EXPLAIN** deparses every subscript.

## Verification

- `TestPort_MultidimensionalArraySubscripts` (PG 18.3 arm) covers:
  - 2-D and 3-D fetches;
  - fewer subscripts than dimensions, and out-of-range subscripts;
  - pg_typeof and arithmetic;
  - bounds decorations;
  - a NULL subscript and the empty array;
  - quoted and NULL elements from a VALUES column;
  - a generate_series double loop.

  It fails on HEAD.
- Regress against a HEAD binary, 9 cases:
  - arrays 748→747 and domain 385→384, both in the inventory;
  - plpgsql 1222→1218 is its known flake;
  - the others are unchanged.
- Gates:
  - units;
  - parser tests and goldens;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm;
  - TPC-DS fire set (99/99 match, no plan changed).

## Left open

- A 2-D value cannot be stored in an array column: the codec writes ndim=1
  (M0150-0072). The test therefore uses literals and VALUES.
- Multidimensional slices and `array_dims` / `array_ndims` / `array_length`
  on a 2-D array are wrong (M0150-0073, S2).
- `(('{{1,2},{3,4}}'::int[])[2])[1]` returns NULL. PG raises
  `cannot subscript type integer`, because the parenthesized base is typed
  int4, which has no subscripting. goopg's subscript arm does not check that
  the base type is subscriptable (ledger).
