# Working Set — loop end 2026-12-13 (M0146-0161a [x])

- Task: M0146-0161a done (banner item 0, privilege list). Nothing half-finished.
- Files: executor/object_acl.go, executor/acl_merge.go (new); parser
  buildObjectACLChange; catalog/acl_restore.go aclItems; postmaster/server.go
  rollbackOpenTxnOnTeardown. postmaster/grant_ddl.go and grant_apply.go removed.
- Key symbols: execObjectACLChange, aclApplyGrant, claimACLChange,
  recordCatalogUndo, catalogTupleDeleted, RestoreObjectACL.
- Findings: an in-memory catalog change needs recordCatalogUndo, which a lost
  connection now runs too. pg-regress-runner keeps the given case order:
  test_setup must not be named, or other cases lose their tables.
- Next step: M0150-0002 (REVOKE EXECUTE ... FROM PUBLIC is not enforced). ProcACLText
  is correct; find where the executor should check EXECUTE at a function call
  (has_privilege_objects.go already answers has_function_privilege).
- Waiting for the owner: placement of M0146-0162a, M0150-0007 and M0150-0009
  (S2: any role can grant itself column, database and parameter privileges);
  owner action M0146-0162c.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0146-0161a.
- In-flight: none.
