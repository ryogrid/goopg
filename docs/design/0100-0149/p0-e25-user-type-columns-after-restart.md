# P0-E25 — columns of user-defined types keep their type over a restart

Status: done (2026-12-13). This is a correctness fix (S2, wrong results and unvalidated data), not plan-parity work. No
planner change.

## The defect

`pg_attribute.atttypid` is the only record of a column's type. The startup reload turned it back into a name with
`catalog.OIDToTypeName`, which knows built-in types only and answers `text` for the rest. After one restart, every column of
an enum, domain or range type, and of an array of one, was therefore a `text` column:

- enum columns sorted by label text; numeric, array and range values were misread, or their rows could not be read;
- domain CHECK, NOT NULL and typmod were not applied;
- DROP TYPE and DROP DOMAIN saw no dependent column and succeeded;
- the next ALTER TABLE wrote `atttypid = text` to disk, which made the loss permanent.

In a database made by CREATE DATABASE the types themselves were gone too: enum labels and domain CHECKs were written to the
default database's pg_enum and pg_constraint, and only that database was read at startup.

## What goopg does now

- **Types before tables.** `reloadUserTypesFromHeap` (internal/initdb) loads one database's enums, range types and domains
  before its tables, at startup and when a running standby refreshes its catalog.
- **OID back to type.** `columnTypeFromCatalog` restores what CREATE TABLE had stored: the type's name and array flag, or for
  a domain the storage type with its typmod plus `DeclaredTypeName`. `executor.UserTypeByOID` does the lookup.
- **A domain knows its base's OID.** CREATE DOMAIN stored `typbasetype = text` for a base that is itself a domain, a range or an
  array. `SetDomainBaseOID` records the real base and, below any further domains, the storage type. pg_type and pg_attribute
  rows take their length, alignment and category from it, as `DefineDomain` (typecmds.c) copies them from the base.
- **Each database has its own rows.** Enum labels and domain CHECKs go to the session database's heaps. Startup still reads
  the default database's as well, matched by type OID, and a delete stamps both, so clusters older binaries wrote keep working.
- **Names resolve in the table's database.** Two databases may each have a type `mood`. Rewriting a table's pg_attribute rows
  looks in its own database first.

## Enum values are checked when they are stored

The task's repro also needed `INSERT INTO em VALUES ('zzz')` to fail. It succeeded without a restart too: no write path ran an
enum's input function. `enumIn` (record_in.go) is `enum_in`. INSERT, UPDATE, MERGE and COPY call it through
`coerceRowForConstraintChecks`, for arrays of enums and enum fields of composites as well, and a cast uses the same
function. Labels are compared exactly; a cast used to ignore case. COPY into a range column now runs `range_in`, which it skipped.

## Not covered

- Composite types are not in the registry after a restart, so their columns still reload as `text` (P0-E26). The lookups here
  already handle them.
- A domain over a domain, range or array that an older binary created has `typbasetype = text` on disk. The real type is recorded
  nowhere, so a table with such a column is still misread, as it was by the older binary.
- Invalid enum labels that were stored before this change stay in the table.
- Defects found on the way that also exist without a restart: M0150-0014 to M0150-0020.

## Verification

- `TestPort_UserTypeColumnsSurviveRestart`: eleven column types in two databases, each with its own types of the same names;
  after two restarts, after an ALTER TABLE that follows a restart, and on a goopg standby that was running when the types were
  created. Expected texts are PG 18.3's.
- By hand: a cluster written by the previous build and opened by this one.
- Regress, 30 type and DDL cases against the previous build: unchanged (plpgsql and polymorphism vary between runs on both).
