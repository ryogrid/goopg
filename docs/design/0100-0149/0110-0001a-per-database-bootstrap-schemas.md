# 0110-0001a — Bootstrap schemas are per-database (DROP / RENAME / OWNER of `public`)

Status: accepted (2026-12-21). Task: M0110-0001a (S2, filed by the
002\_pg\_dump port M0110-0001).

## Problem

PostgreSQL gives every database its own `pg_namespace` catalog. The
bootstrap rows (`pg_catalog` 11, `pg_toast` 99, `public` 2200,
`information_schema` 13273) come from the template, so they have the same
OIDs everywhere, but each database owns its copy. `DROP SCHEMA public`,
`ALTER SCHEMA public RENAME TO …` and `ALTER SCHEMA public OWNER TO …`
change only the current database.

M0119-0006 already made goopg's user schemas per-database
(`tableNamespace.schemas`), and their owners and heap TIDs too. The
bootstrap schemas stayed in one shared map, `inMemoryState.schemas`. DROP
SCHEMA public deleted the entry from that map, and RENAME re-keyed it, so
the change hit every database at once. `002_pg_dump.pl` runs `DROP SCHEMA
public` in one database and `ALTER SCHEMA public OWNER TO` in another. After
that, `postgres` had no `public`, `CREATE TABLE public.x` failed with
3F000, and pg\_dump failed with "schema with OID 2200 does not exist".

Durability had a second bug. Nothing recorded the heap TIDs of a database's
bootstrap rows, so `deleteSchemaCatalogHeapRow` deleted nothing (a dropped
`public` came back at restart). For the same reason, `updateSchemaCatalogHeapRow`
inserted a second row with OID 2200 instead of updating the first. The
restart reload also skipped every row with an OID below `FirstUserOID`.

## Design

- **The shared bootstrap map is never edited.** Its many
  `c.schemas["public"]` fallbacks keep resolving to 2200.
- **`tableNamespace.hiddenBootstrap`** holds the bootstrap names a database
  no longer has under that name:
  - **DROP** (`unregisterSchemaLocked`) hides the name.
  - **RENAME** hides the old name and adds the new name to the database's
    own `schemas` with the bootstrap OID. The owner moves with it: the
    default owner was keyed by the name `public`.
  - **CREATE SCHEMA public** after a DROP gives the database its own schema
    with a new OID and an ordinary owner. The `pg_database_owner` default
    now applies only while the name resolves to OID 2200.
- **Lookups scoped to a database** (`schemaOIDLocked` with a dbOid, via
  `bootstrapSchemaLocked`) and the per-database `pg_namespace` row builder
  (`allSchemasLocked`) skip hidden names. A lookup with no dbOid keeps the
  process-wide answer (any database has it), as M0119-0006 defined.
- **Heap rows.** When a bootstrap schema has no cached TID,
  `schemaHeapTIDByScan` (`internal/executor/sys_pg_namespace.go`) finds
  its live row by OID in the connection's `pg_namespace` heap. DROP then
  writes a real heap DELETE and ALTER a real heap UPDATE.
- **Restart.** `reloadBootstrapSchemaRows` (`internal/initdb/catalog_heap_reload.go`)
  compares each database's heap with the bootstrap set:
  - a missing row hides the name;
  - a row under another name means a rename;
  - a surviving row reloads its owner and TID.

  A heap without the `pg_catalog` row predates the initdb seed, so it
  decides nothing. The standby catalog refresh runs the same pass.

## Not done (ledger rows 2026-12-21 M0110-0001a)

- **Comments.** The comment store (`c.comments`, which backs
  pg\_description) is still process-wide. A `COMMENT ON SCHEMA public`, or
  a comment on any other object below `FirstUserOID`, shows in every
  database. Filed as M0110-0001a1.
- **Templates.** `CREATE DATABASE … TEMPLATE t`, where `t` has no tables,
  copies the default database's user schemas, not `t`'s
  (`resolveCreateDatabaseTemplate` returns `srcOid` 0). A template's
  dropped or renamed `public` is not carried over either. Filed as
  M0150-0108.
- **Unscoped name lookup.** `SchemaNameForOID(2200)` has no database
  argument and still returns `public` in a database that renamed it.
- **ACL display.** `aclOwnerDisplay` for `public` is process-wide.

## 0001a1 — comments are per\-database \(done 2026\-12\-21\)

- **PG:** pg\_description is a per\-database catalog\. A COMMENT ON an object whose OID every database shares, such
  as schema public or a builtin function, changes that database's row only\. pg\_shdescription, which holds
  comments on databases, roles and tablespaces, is shared\.
- **goopg before:** the comment store keyed comments by \(classoid, objoid, objsubid\) only\.
- **Now:**
  - commentKey carries DBOid: the namespace oid, 0 for the shared classes, and commentEveryDB for initdb's
    descriptions\.
  - SetComment and GetComment take the connection's database \(commentDBOid at all 35 executor call sites\)\.
  - COMMENT … IS NULL on an initdb description in one database stores an empty override there, so the other
    databases keep it\.
  - CommentsForDB merges shared, own and un\-overridden initdb rows\.
  - pg\_description renders them through VirtualRowsForDB, and AllComments is the default database's view\.
- **Result:** probed with d1 and d2, where public's comment and a table comment stay in their database\. Regress
  create\_table\_like 40 → 39, create\_view 1148 → 1140\. TestCommentsArePerDatabase\.
- **Remaining \(ledger\):**
  - CREATE DATABASE does not copy the template's own comments\.
  - Comments are not persisted at all \(M0150\-0033\)\.
  - COMMENT ON DATABASE / ROLE / TABLESPACE still has no writer \(ledgered earlier\)\.

## M0150\-0108 — CREATE DATABASE … TEMPLATE copies the bootstrap schema state \(done 2027\-01\-02\)

- **PG:** createdb copies the template's pg\_namespace, so a template without public, with public renamed, or
  with public owned by another role gives a database in the same state\.
- **goopg before:** only the template's user schemas were copied \(CopyUserSchemas\); the new database got the
  bootstrap rows back, and a renamed public was inserted as a second row with OID 2200\.
- **Now:**
  - catalog BootstrapSchemaChanges lists a database's dropped, renamed and re\-owned bootstrap schemas\. An owner
    equal to pg\_namespace\.dat's \(pg\_database\_owner for public, the bootstrap superuser for the others\) is not a
    change, because the restart reload records every bootstrap owner\.
  - HasTemplateObjects counts those changes, so such a template takes the copy path, not FILE\_COPY\.
  - CopyBootstrapSchemaChanges copies the hidden names and owners\. executor ApplyTemplateBootstrapSchemaRows then
    deletes or updates the new database's copied rows in its catalog transaction, before the user schemas' rows
    are written \(a re\-created public reuses the name\)\.
- **Result:** the five shapes \(dropped, renamed, re\-owned, dropped and re\-created, dropped only\) give PG 18\.3's
  rows, across a restart\. TestPort\_CreateDatabaseTemplateBootstrapSchemas\.
- **Remaining \(ledger\):** the template's ACL on public is not copied \(M0150\-0159\); the new heap reaches the rows
  by delete and update, so it holds dead tuples PG's page copy does not\.
