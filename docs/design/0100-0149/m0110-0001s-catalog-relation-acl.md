# M0110-0001s — GRANT / REVOKE on system relations, and acldefault role names

Status: done 2027-01-03. Found by `002_pg_dump.pl` ("should dump REVOKE SELECT
ON TABLE pg\_proc FROM public", "should dump ALTER DEFAULT PRIVILEGES FOR ROLE
regress\_dump\_test\_role REVOKE SELECT").

## What PostgreSQL does

- initdb leaves an explicit `relacl` on every system catalog and view
  (`system_views.sql` GRANTs, recorded in `pg_init_privs`). A GRANT or REVOKE
  on one starts from that ACL and rewrites the relation's `pg_class` row
  (`ExecGrant_Relation`, `aclchk.c`). From then on the stored ACL alone decides
  access (`pg_class_aclmask`); nothing about PUBLIC is hard-wired.
- `acldefault(objtype, owner)` renders the owner by name (`aclitemout` /
  `putid`), for any role.

## What goopg did

- System relations had no stored ACL; `relationACLObject` hard-wired
  initdb's PUBLIC grant, so a REVOKE from PUBLIC changed nothing in privilege
  checks. A catalog that goopg serves only from its captured `pg_class` row
  (pg\_proc, pg\_stat\_activity, ...) did not even show the new `relacl`.
- GRANT / REVOKE started from `acldefault` (owner only), not initdb's ACL.
- Nothing was written to the `pg_class` heap, so a restart lost the change.
- `acldefault` printed every role except the bootstrap superuser by OID, and
  pg\_dump's default-privilege diff came out wrong (`REVOKE ... FROM "16385"`).

## What goopg does now

- `catalog.InitdbRelationACL(oid)` is a relation's `pg_init_privs` ACL; a
  GRANT or REVOKE on a system relation starts from it (`aclTarget.items`).
- Once an ACL is stored, it replaces the hard-wired initdb grants
  (`relationACLObject`, and `relationACLStored` in `relPermitted`'s system-view
  shortcut). Superuser-only rights on catalogs are unchanged.
- `PGClassRowsForDBOid` overlays the stored ACL on captured-only rows.
- `resyncCatalogClassACL` rewrites the initdb `pg_class` heap row with the new
  `relacl` (other columns kept, index entries re-inserted). At start,
  `reloadACLColumn` loads a system relation's `relacl` when it differs from
  initdb's, so the store stays empty for untouched catalogs.
- `acldefault` resolves roles through the catalog (`roleNameForACL`).

## Still different

- The ACL keys use the relation's registered database; for a virtual catalog
  in a non-default database this may not be that database (ledger row).
- A system relation without a `pg_init_privs` row or without an initdb heap
  row keeps the old behaviour (the change lives in memory only).

Test: `TestPort_CatalogRelationACL` (internal/testport/catalog\_relation\_acl\_test.go).
