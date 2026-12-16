# Output-parameter records print reg* fields as names

Status: done 2026-12-16 (M-NIGHTLY: TestPort\_RegressSuite `truncate`,
AI-20261213-002057-001 / AI-20261214-013440-002 / AI-20261215-011341-001).

## Problem

A function with several output parameters returns a record, and
`SELECT * FROM f()` splits that record back into columns. When an output
column was `regclass`, goopg printed the OID (`16385`) where PG prints the
relation name. This happened for plpgsql and SQL functions, set-returning or
not. `select f()` printed `(16385,1)` where PG prints `(t1,1)`.

In regress `truncate`, `tp_chk_data()` hit this and the must-pass case lost
5 lines.

The trigger was commit cdb3a4fe5. It made `oid::regclass` keep the OID and
leave the name to the wire formatter. The record packers, however, wrote each
field with its raw value, and the column `SELECT *` gets back is the text of
that field, so the formatter never saw a regclass value to render.

## What PG does

`record_out` (utils/adt/rowtypes.c) calls each column's own output function.
For a regclass column that is `regclassout`, which prints the relation name.
Reading the record back runs the column type's input function, so the name
becomes an OID again.

## Fix

`regFieldsAsNames` (internal/executor/record\_reg\_fields.go) replaces every
reg*-typed field that holds an OID with the name its output function prints.
It uses `RegOutRendererVisible`, the same renderer the cast and wire paths
use, with search\_path visibility applied.

It is called at each place an output-parameter record is packed:
- an SQL function's final row;
- an SQL function's set of rows;
- plpgsql RETURN QUERY;
- the plpgsql OUT-variable record (`plpgsqlOutParamResult`, which now takes
  the Context).

For the field types, the SQL-function and RETURN QUERY paths use the query's
output schema; the OUT-variable path uses the routine's OUT and INOUT
parameter types.

## Verification

- Regress `truncate` goes from 7 to 2 mismatched lines. The remaining 2 are
  M0149-0135. `TestPort_RegressSuite/truncate` passes and fails on HEAD.
- A probe against PG 18.3 of plpgsql and SQL functions with regclass and
  regtype OUT columns matches exactly. It covers SETOF and scalar functions,
  INOUT, RETURN QUERY, RETURN NEXT, the `select f()` record text, and
  `x::oid` on the split column.
- rangefuncs, create\_function\_sql, misc\_functions, oidjoins and
  foreign\_key are unchanged against a HEAD build. plpgsql varies by about
  ±10 lines on the same build (known nondeterminism).

## Not done

- The packers still write a field by its Go kind rather than through the
  declared column type's output function. Only the reg* family is mapped.
- The split column holds the name as text rather than a typed regclass value;
  casts reconvert it.
