# P0-E26 — composite types survive a restart

Status: done (2026-12-13). This is a correctness fix (S2, wrong results and unvalidated data), not plan-parity work. No
planner change. It completes P0-E25, which did the same for enums, domains and ranges.

## The defect

CREATE TYPE ... AS wrote its pg_type, pg_class and pg_attribute rows, but nothing read them at startup. After one restart the type
was unknown: field selection failed, a new column of the type became `text`, an existing column reloaded as `text`, input was not
checked, and DROP TYPE said the type did not exist while its rows stayed in the catalogs.

## What goopg does now

- `scanUserCompositeTypes` (internal/initdb) reads one database's pg_class rows of relkind `c` with their pg_type and pg_attribute
  rows. A pg_type row of typtype `c` is not enough: every table has such a rowtype.
- Order in `reloadUserTypesFromHeap`: composite types by name, then enums, ranges and domains, then the composites' attributes.
  A domain may be over a composite, and an attribute may have any type. Collations now load before the types, because an
  attribute names its collation by OID.
- `InMemory.ReplaceCompositeTypes` installs the complete set for a database. On a running standby a type renamed or dropped on the
  primary therefore goes away.
- An attribute's type is turned back into its SQL spelling, which is what CREATE TYPE records.

## Found on the way and fixed, because a restart now shows it

- ALTER TYPE ... RENAME TO and OWNER TO on a composite type changed memory only. They now rewrite the catalog rows, as do ALTER TABLE
  ... OF and NOT OF for `reloftype`, which is read back so that DROP TYPE sees typed tables.
- CREATE TYPE ... AS with the name of an existing composite silently replaced it, also when tables used it. It now fails with 42710.
- An attribute's type is looked up in the type's own database first.
- The virtual pg_class listed the composite types of every database. It now lists those of its own.
- DROP TYPE did not see an array attribute of a composite type (`x st[]`).
- `timestamp(p)`, `timestamptz(p)`, `time(p)` and `timetz(p)` columns lost their precision in a restart.

## Not covered

- Renames and owner changes that an older binary made are not on disk and come back undone.
- Base and shell types still have no catalog rows and vanish (M0150-0021).
- A running goopg standby ignores ALTER TABLE and DROP TABLE on a table it already knows, so it misses NOT OF too (M0150-0022).
- Defects found on the way that also exist without a restart: M0150-0023 to M0150-0027.

## Verification

- `TestPort_CompositeTypesSurviveRestart`: attributes of every kind of type, owner, rename, dependents, functions and a typed table, in
  two databases; after two restarts, after ALTER TYPE and ALTER TABLE that follow a restart, and on a goopg standby that was running when
  the types were created, renamed and dropped. Expected texts are PG 18.3's.
- By hand: a 25-query script in two databases gives the same output before and after one and two restarts; a cluster written by the
  previous build and opened by this one.
- Regress, 32 type and DDL cases against the previous build: dependency 25 -> 23, the rest unchanged (plpgsql and polymorphism vary
  between runs on both).
