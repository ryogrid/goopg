# M0110-0001v — CREATE FUNCTION ... SUPPORT

Status: done 2027-01-03. Found by `002_pg_dump.pl` ("should dump CREATE
FUNCTION ... SUPPORT").

## What PostgreSQL does

`interpret_func_support` (functioncmds.c) looks the SUPPORT name up as a
function of one `internal` argument ("function %s(internal) does not
exist"), requires it to return `internal` ("support function %s must return
type internal"), and requires a superuser ("must be superuser to specify a
support function"). The OID goes to `pg_proc.prosupport`; pg\_dump's
dumpFunc emits `SUPPORT <regproc>`.

## What goopg did

The grammar parsed SUPPORT and dropped it; prosupport was always 0 / `-`.

## What goopg does now

- The grammar keeps the name (`CreateFunctionStmt.Support`).
- `functionSupport` (internal/executor/function\_support.go) is
  interpret\_func\_support over user routines and the generated built-in
  pg\_proc tables (`BuiltinProcOIDsByName`, `BuiltinProcArgTypeNames`,
  `BuiltinProcReturnTypeOID`), with PG's three errors.
- `catalog.Routine.Support` carries the OID; it persists in the routine's
  JSON and the pg\_proc heap row, and the pg\_proc view renders it as
  regprocout does (`prosupportText`).

## Still different

- `ALTER FUNCTION ... SUPPORT` is still parsed and ignored.
- No pg\_depend row on a non-pinned support function.
- A user support function outside pg\_catalog is always schema-qualified in
  prosupport; regprocout qualifies only when it is not visible.

Test: `TestPort_FunctionSupportDump`.
