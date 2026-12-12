# M0146-0161 — GRANT and REVOKE are stored in the catalogs

Status: done (2026-12-13). This is a correctness fix (S2, privilege and durability), not plan-parity work.

## The defect

An object's ACL lived only in the in-memory store (`InMemory.tableACLs`). After a restart every GRANT was gone, and so
was every REVOKE, which **widens** access: a function whose EXECUTE was revoked from PUBLIC was open again. A side by
side probe against PG 18.3 over every object class showed more:

| object class | heap column written | read back at startup |
| --- | --- | --- |
| table, sequence, view (`relacl`) | at CREATE only | no |
| schema, function, server, wrapper (`nspacl`, `proacl`, `srvacl`, `fdwacl`) | always NULL | no |
| type, domain (`typacl`) | at GRANT, then lost at the next ALTER | no |
| column (`attacl`) | yes | no |

In a database made by `CREATE DATABASE`, GRANT resolved names in the default database and recorded nothing.

## What goopg does now

PG's `ExecGrant_common` updates the object's catalog tuple. goopg keeps its store as the runtime copy and treats the
column as the stored form.

- **One recorder.** `aclPrivs.apply` (`internal/postmaster/grant_apply.go`) replaces the per-class copies. It resolves
  names in the connection's database, matches the owner by its real name (only an owner called `postgres` was
  recognised before), and starts from `acldefault` only while the ACL is NULL. A later GRANT used to give PUBLIC back
  an EXECUTE that had been revoked.
- **Writing.** `execAutocommitACL` changes the store and rewrites the changed rows (`executor.SyncObjectACL`) in one
  transaction. A standby or a read-only session refuses the statement (25006). The row builders take the ACL from the
  store, so an unrelated ALTER keeps it.
- **Reading.** `reloadObjectACLsFromHeap` (`internal/initdb/acl_reload.go`) is one pass over all seven columns in
  every database, after the roles are loaded. A running standby repeats it in its catalog refresh, so it also sees a
  later REVOKE, and takes the relation's owner from the same row.

### Two traps in the stored form

- **An unknown grantee must not be written.** The encoder turned a role it could not resolve into OID 0, which is
  PUBLIC. Such an item is now dropped.
- **Old clusters hold an empty array, not NULL.** Before M0149-0001g slice 12 goopg wrote a zero-dimensional array in
  every ACL column. Read as an ACL it means "everything revoked" and locks each owner out; the TPC-H spot-check caught
  this. PG never writes that form, and an ACL emptied by REVOKE is one-dimensional, so `ACLColumnIsNull` can tell them
  apart.

## A standby lost replayed rows

The extra refresh work exposed an older race (`TestE2E_FailoverPGtoGoopg`, 6 of 30 runs; ledgered without a cause on
2026-10-21). Replay writes pages straight to the data files. `InvalidateBlock` then drops the buffer, but leaves a
pinned one alone. A query reading that page kept the old copy, its hint bits made it dirty, and the background writer
put it over the replayed page. The rows were gone, and replay stopped for good at the next record for the page.

PG's replay changes the shared buffer itself. `Pool.SetHotStandby` gives the same result with two rules: hint bits do
not dirty a page on a standby, and a buffer that was pinned is refreshed from the file after each record, under the
content lock (`RefreshStaleBlocks`). With them the test passed 40 of 40 runs.

## Not covered

- GRANT inside a transaction block or a multi-statement query still records nothing, and so do `ON ALL TABLES IN
  SCHEMA` and `REVOKE GRANT OPTION FOR` (M0146-0161a). Nor is the caller's right to grant, or the role's existence,
  checked.
- `pg_parameter_acl` has no stored rows (M0146-0161b).
- Schema `public` has the same OID in every database and one entry in the store, so its ACL is shared by all of them.
- An ACL left with only the owner's full default shows as NULL where PG shows the owner's entry.
- A column privilege is stored but not honoured by SELECT (M0150-0008).

## Verification

`TestPort_ObjectACLsAreDurable` compares the ACL texts with PG 18.3's and tries allowed and refused reads, in two
databases, on the primary, after its restart, on a goopg standby and on a PG 18.3 standby; then a REVOKE must reach
all of them. Unit tests: `acl_restore_test.go`, `TestRecordACLOwnerAndDefaults`, `TestACLColumnIsNull`,
`TestEncodeAclItemDropsUnknownGrantee`, `TestHotStandbyPoolFollowsReplay`.
