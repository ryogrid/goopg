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

## M0110-0001e1 — the domain's COLLATE

DefineDomain sets `domaincoll` from the COLLATE clause (`get_collation_oid`),
or else from the base type's `typcollation`. If the domain has a collation but
the base is not collatable, it raises 42804 "collations are not supported by
type %s" at the type name. Before this change, both of goopg's parsers
dropped the clause.

- **Statement.** `CreateDomainStmt.Collation` holds the clause.
  `TypePos()` gives the base type's offset.
- **Resolution** (`resolveDomainCollation`):
  - a qualified name is looked up in that schema; the seeded collations live
    in `pg_catalog`;
  - a bare name is looked up as a built-in first, then as a user collation;
  - a miss is 42704 with no position.
- **Catalog and rendering.** `catalog.Domain.Collation` is rendered as the
  typcollation of the domain and of its array type (`domainCollation`). PG
  gives the array type the domain's collation too.
- **Persistence.** The reload copies `pg_type.typcollation` back.
- **pg_dump** prints `COLLATE pg_catalog."C"` because the domain's collation
  differs from the base's.

Not done: expressions over a domain value do not yet take the domain's
collation as their implicit collation. goopg derives a column's collation
from its declared COLLATE or its base type.

## M0110-0001e2 — the domain's schema

execCreateDomain already resolved and stored `Domain.NamespaceOID`, and the
reload already read it back. The problem was on the rendering side: every row
builder hard-coded public.

- `Domain.EffectiveTypeNamespace()` returns `NamespaceOID`, or public when it
  is unset. It is used for:
  - the domain's typnamespace and its array row's typnamespace;
  - the connamespace of its CHECK and not-null constraint rows, in both the
    virtual view and the heap row.
- A missing schema now raises 3F000 (`LookupCreationNamespace`). Before, the
  domain silently fell back to public.

**Fix to e1.** PG copies a domain's typcollation into attcollation (heap.c).
goopg's attcollation kept the base type's collation, so pg_dump printed
`COLLATE pg_catalog."default"` on every column of a COLLATE domain. Three
places now use `domainCollation`, and they must stay in step:
- `buildUserPGAttributeRow`, for scalar and array columns;
- the composite-field builder;
- `IndexKeyColumnCollationOID`, which must agree with attcollation.

**Not done (e2a).** The registry key is (database, name), so two schemas
cannot each hold a domain of the same name. The enum, composite and range
registries share that keying.

## M0110-0001e2a — domains keyed per schema

pg_type has a unique key on (typname, typnamespace), so two schemas may each
hold a domain `d`. goopg keyed domains on (database, name).

- **Registry key.** `domainKey(db, ns, name)` adds the namespace; 0 is read
  as public.
- **Resolution.** `domainEntryLocked` is the single resolver, and every
  catalog domain method goes through it: LookupDomain, DropDomain,
  RenameDomain, the Set\* methods, constraint add/drop/rename, and
  recovery.
  - A qualified `schema.name` resolves in that schema only.
  - A bare name takes the single match, else public, else the lowest OID.
    This stands in for TypenameGetTypid's search_path walk under the
    default `"$user", public`.
  - The no-database fallback (`lookupDomainByNameLocked`) uses the same
    preference, so its answer is deterministic.
- **Creation.** CREATE DOMAIN resolves the schema first, then calls
  `RegisterDomainInNamespace`, which checks for duplicates per schema.
- **Operations on a named domain.**
  - `AlterDomainStmt.Schema` carries the qualifier into execAlterDomain.
  - DROP DOMAIN and `dropDomainObject` pass `schema.name`
    (`DomainQualifiedName`).
  - DropDomain's dependency scan matches the resolved domain's bare name.
- **Columns.** A column records its domain by bare name
  (`Column.DeclaredTypeName`), and many dependency scans compare that string.
  A qualified column type that names a domain the bare name would not
  resolve to is therefore refused with 0A000 (`checkQualifiedDomainRef`), so
  it is never silently bound to the other domain. Recording the domain on
  the column is M0110-0001e2b.

## M0110-0001e2b — a column records its domain

A column stores `catalog.DomainReference(d)` as its `DeclaredTypeName`:

- the bare name for a domain in public, because a bare name always resolves
  to public first;
- `schema.name` for any other domain.

The stored reference therefore keeps naming the same domain even after a
same-named domain is created in another schema. The e2a 0A000 guard is gone.

- **Writing the reference.** `resolveDomainColumnType` resolves a
  schema-qualified column type in its schema. It serves CREATE TABLE, ADD
  COLUMN and ALTER COLUMN TYPE.
- **Restart.** `columnTypeFromCatalog` rebuilds the same reference from
  atttypid.
- **Dependency scans** compare identity, not spelling:
  - `drop_type_dependents` matches by domain OID (`columnDomain`), and lists
    domains by their qualified names;
  - `typeUsesDomainLocked` and `DropDomain` compare resolved registry
    entries.
- **Default database.** The domain registry normalises database 0 to the
  default database, both when registering and when resolving.

**Not done (e2c).** A bare type name still ignores search_path: it takes the
single match, else public, else the lowest OID. PG raises 42704 for a domain
outside search_path. Error texts print the bare type name, where PG's
getObjectDescription qualifies a type that is not visible.

## M0110-0001e2c — bare domain names follow search_path (column DDL)

PG resolves a bare type name with TypenameGetTypid: pg_catalog first (it is
implicit), then the schemas on search_path. `resolveDomainColumnType` now
does the same; it serves CREATE TABLE, ADD COLUMN and ALTER COLUMN TYPE.

- **Bare name.** The first schema on the path that holds a domain of that
  name wins (`searchPathSchemas`).
- **Domain only off the path.** That is 42704 `type "d" does not exist`, at
  the type's position. The exception is a name that spells a built-in type
  (`isBuiltinTypeName`), which still resolves to the built-in.
- **Qualified name with no domain in its schema.** That is also 42704. It no
  longer falls through to the global by-name resolution (`ResolveColumnType`),
  which would bind another schema's domain.
- **CREATE DOMAIN without a schema** now goes to the creation namespace: the
  first existing schema on search_path, or 3F000 "no schema has been selected
  to create in". It used to go to public whatever the path. An intermediate
  build without this fix took regress collate from 149 to 163 lines:
  `SET search_path = collate_tests` then `CREATE DOMAIN testdomain_p`, and the
  domain was no longer findable.

**Not done (e2d).**
- Casts, function signatures and `CREATE DOMAIN … AS d` still resolve bare
  names by the single / public / lowest-OID rule.
- The enum, composite and range registries still create unqualified types in
  public.

## M0110-0001e2d — bare domain names in casts and routine signatures

e2c covered column DDL. The other places where a user writes a type name
still found a domain in any schema. PG resolves each of them with
typenameType, which calls TypenameGetTypid (pg\_catalog, then search\_path).
A domain that exists only outside the path is therefore 42704.

One predicate serves every site: `domainOffSearchPath(im, schemas, dbOid,
name)` in `executor/operators_ddl.go`. It is true when all of these hold:

- the bare name is a registered domain;
- the name is not a built-in type;
- no same-named domain lives in pg\_catalog or in a schema on the path
  (`domainOnSearchPath`);
- no enum, composite, range, multirange or table row type has that name.

`domainOnSearchPath` compares each candidate domain's own schema
(`SchemaNameForOID(EffectiveTypeNamespace())`) with the path entries. A
qualified `schema.name` registry lookup is not used, because the per-schema
key does not reach information\_schema's domains.

| site | PG source | goopg error |
|---|---|---|
| `::d`, `CAST(… AS d)`, `d[]` | transformTypeCast → typenameType | 42704 `type "d" does not exist` at the type (analyzer `TypeNameExists`) |
| `CREATE DOMAIN d2 AS d` | DefineDomain → typenameType | 42704 `type "d" does not exist` at the base type |
| `CREATE FUNCTION f(x d)`, `CREATE PROCEDURE p(x d)` | interpret\_function\_parameter\_list | 42704 `type d does not exist` (no quotes) at the type |
| `RETURNS d` | compute\_return\_type | 42704 `type "d" does not exist`, no position |

The analyzer has no session. `TypeNameExists` peels the catalog wrappers
(`sessionTypeScope`) to find the outermost `SearchPathCatalog` that has
`GetSchemas`, and takes the path and the database from it. When there is no
such layer (a session-less plan), the check is skipped, as before.

**Verification.** `TestDomainBareNameInCastsAndRoutines` covers each site off
the path and on it, the qualified forms, and the session-less skip.
`TestCreateFunctionCapturesBareArgTypeSchema` now creates its function with
`public, offpath` on the path, because PG rejects the bare off-path domain
argument. A probe against PG 18.3 matched on every statement except the
domain CHECK on a cast (M0150-0114). For regress, the new build and a HEAD
worktree gave the same mismatch counts on domain, namespace, create\_type,
collate, dependency, create\_function\_sql, alter\_table, create\_table,
polymorphism, create\_cast, typed\_table, rangetypes, enum, plpgsql and psql.

**Not done (M0150-0116).**
- A cast to a bare name that is on the path still binds through
  `LookupDomain`'s single / public / lowest-OID rule (expr.go cast arms,
  `domainCastWithTypmod`, `castDomainBase`). It does not take the first
  schema on the path. The rejection above is path-correct; the binding is
  not.
- Enum, composite and range names, and their CREATE namespace, do not follow
  search\_path yet.
- The postmaster's `searchPathSchemas` turns an empty `search_path` into
  `public`, so `SET search_path = ''` still finds public's domains.
