# M0110-0001e — a domain's NOT NULL as a pg_constraint row

Status: accepted (2026-12-21)

## Problem

002_pg_dump creates a domain with a named not-null constraint and comments on
it:

```sql
CREATE DOMAIN dump_test.us_postal_code AS TEXT COLLATE "C" DEFAULT '10014'
    CONSTRAINT nn NOT NULL CHECK (VALUE ~ '^\d{5}$' OR VALUE ~ '^\d{5}-\d{4}$');
COMMENT ON CONSTRAINT nn ON DOMAIN dump_test.us_postal_code IS 'not null';
```

goopg's grammar accepted `CONSTRAINT name CHECK` but not
`CONSTRAINT name NOT NULL`. Its domain NOT NULL was only the
pg_type.typnotnull flag. Since PG 17, DefineDomain also records a
pg_constraint row (`domainAddNotNullConstraint`) with:

- contype 'n';
- contypid set to the domain;
- conkey and conbin NULL;
- the given name, or `<domain>_not_null`.

pg_dump 17+ (`getDomainConstraints`) reads `contype IN ('c','n')`.
`dumpDomain` prints `CONSTRAINT nn NOT NULL` when the name is not the
generated default.

## Design

- **Grammar.** `domain_constraint` gains `CONSTRAINT ColId NOT NULL` and
  `CONSTRAINT ColId NULL`. NULL-ness clauses are now positioned values
  (`domainNullClause`). `applyDomainConstraints` applies them in written
  order, as DefineDomain's `nullDefined` loop does, and records PG's two
  errors on the statement (`NullClauseError`, raised by execCreateDomain):
  - a clause that flips NULL-ness: "conflicting NULL/NOT NULL constraints"
    (42601);
  - a repeated NOT NULL: "redundant NOT NULL constraint definition" (42P17);
  - both are reported at the clause's position.
- **Catalog.** `Domain.NotNullName` / `NotNullOID` are set exactly when
  `NotNull` is.
  - `AddDomainNotNull` follows ChooseConstraintName: a numeric suffix when
    one of the domain's CHECKs already holds the name.
  - `SetDomainNotNull` adds or clears the constraint (AlterDomainNotNull).
  - `DropDomainConstraint` and `RenameDomainConstraint` also match the
    not-null constraint.
- **Rows.**
  - The virtual pg_constraint builder emits a contype 'n' row.
  - `buildPGConstraintRowForDomainNotNull` / `writeDomainNotNullConstraintRow`
    write the heap row; it is written at CREATE and SET NOT NULL, deleted at
    DROP NOT NULL, DROP CONSTRAINT and DROP DOMAIN, and re-written at RENAME.
  - The startup reload (`reloadUserDomainsFromHeap`) sends contype 'n' rows
    to `NotNullName` / `NotNullOID` instead of `Checks`.
  - `pg_get_constraintdef` deparses the row as `NOT NULL`.
- **COMMENT ON CONSTRAINT … ON DOMAIN** resolves the not-null constraint
  too.

## Verification

- `TestDomainNotNullConstraint`.
- On a live probe:
  - pg_dump emits `CONSTRAINT nn NOT NULL` and the `COMMENT ON CONSTRAINT nn`
    line;
  - names, typnotnull and rows survive a restart;
  - a rolled-back DROP NOT NULL leaves the constraint in place.
- Regress domain: 384 → 379 mismatched lines against a HEAD worktree
  baseline. Both DefineDomain errors now match, carets included.

## Not done

- 002's regexp also needs:
  - the domain's COLLATE (M0110-0001e1);
  - its schema, since typnamespace is hard-coded to public (M0110-0001e2);
  - PG's CHECK deparse (M0110-0001e3).
- SET NOT NULL does not scan existing columns of the domain for NULLs. This
  was already true before this change.
- Comments do not survive a restart (M0150-0033).
- `CAST(NULL AS d)` is not refused (M0150-0113).
