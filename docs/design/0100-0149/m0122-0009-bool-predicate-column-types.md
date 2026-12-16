# Predicate columns are advertised as boolean

Status: done 2026-12-16 (fix\_plan "Boolean predicate columns are advertised as
`text`", found during M0122-0009).

## Problem

A SELECT-list predicate went out in the RowDescription as `text`
(OID 25). The affected forms were:
- EXISTS;
- IN / ANY / ALL;
- IS \[NOT\] NULL;
- IS TRUE / IS UNKNOWN;
- IS \[NOT\] DISTINCT FROM;
- ILIKE;
- the four regex matches;
- array / range / jsonb / geometric containment, overlap and adjacency;
- IS NORMALIZED.

A typed client decoded `t` as a string, and the type carried through a
derived table, UNION and CREATE TABLE AS (the CTAS column was `text`).

## Cause

The planner's `exprType` (internal/optimizer/planner.go) is what
`wireTypeOID` reads for the RowDescription. It had no arm for `InExpr`,
`ExistsExpr`, `IsNullExpr`, `IsBoolExpr` or `IsDistinctFromExpr`, and its
`BinaryOp` arm listed only `=`, `<>`, `<`, `<=`, `>`, `>=`, LIKE, AND and OR.
Everything else fell through to `unknown`, which goes out as text. The strict
sibling `ExprResultType` already typed these nodes `bool`.

## Fix

- The five predicate node types return `bool`, as `exprType` in PG's
  nodeFuncs.c does for ScalarArrayOpExpr, SubLink, NullTest, BooleanTest and
  DistinctExpr.
- These `BinaryOp` operators also return `bool`, matching
  `pg_operator.oprresult`:
  - ILIKE / NOT ILIKE;
  - `~`, `~*`, `!~`, `!~*`;
  - `@>`, `<@`;
  - `&<`, `&>`, `-|-`.
- `&&` is `bool`, except `tsquery && tsquery`, which is `tsquery`
  (tsquery\_and).
- `is_normalized` (IS \[NOT\] NORMALIZED) returns `bool`; `normalize`
  returns `text`.

## Verification

- `TestPort_PredicateColumnsAreBoolean` (PG 18.3 arm; fails on HEAD) compares
  `\gdesc` for 30 predicate shapes, their values, and a CTAS column type.
- Regress A/B over 18 cases: no case moved, because psql aligns boolean like
  text.
- The fire set shows no plan change.

## Not done (filed)

- M0150-0084: jsonb `?` and text `^@` are "unsupported operator" in goopg.
- M0150-0085: `IS [NOT] JSON` is a syntax error.
- `tsquery && tsquery` executes as a box overlap (tsquery kernel work,
  M0136).
