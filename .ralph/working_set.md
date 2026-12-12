# Working Set — loop end 2026-12-13 (M0146-0161 [x])

- Task: M0146-0161 done (banner item 0, privilege list). Nothing half-finished.
- Files: postmaster/grant_apply.go, executor/acl_sync.go, initdb/acl_reload.go,
  catalog/acl_restore.go (new); storage/bufpool.go SetHotStandby.
- Key symbols: aclPrivs.apply, execAutocommitACL, SyncObjectACL,
  RestoreObjectACL, ACLColumnIsNull, Pool.RefreshStaleBlocks.
- Findings: the ACL store keeps the owner under the key "postgres"; pass the
  owner's name to the ...ACLText renderers. Old clusters hold a 0-dimensional
  array in ACL columns, which must read as NULL.
- Next step: M0146-0161a (GRANT in a transaction block or multi-statement query
  records nothing). It needs a typed GRANT statement: read the goyacc playbook
  section 12 first. SyncObjectACL is ready to be called from the executor.
- Waiting for the owner: placement of M0146-0162a (S2, no owner checks on most
  DDL) and M0150-0007 (S2, flush victim error); owner action M0146-0162c.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0146-0161.
- In-flight: none.
