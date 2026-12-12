# Working Set — loop end 2026-12-12 (M0149-0116 [x])

- Task: M0149-0116 done (banner item 0, privilege list). Nothing half-finished.
- Files: internal/executor/operators_ddl.go (subscription checks,
  checkCurrentRoleExists), subscription_options.go (checkConninfoPassword),
  catalog/pubsub.go (PasswordNotRequired).
- Key symbols: checkSubscriptionOwner, checkSubscriptionAlter, currentRoleOID.
- Findings: checkSubscriptionOwner (HasPrivsOfRole over underlyingInMemory) is
  the right model for an owner check; checkCommentObjectOwner is not. Unit
  fixtures that run DDL as a role must register that role first.
- Next step: M0146-0161 (table GRANTs lost on restart), then M0146-0161a. Its
  entry has the resume point: rewrite the pg_class row when the ACL changes and
  reload relacl at Open. changeTableOwner (M0146-0162) already rewrites that row.
- Waiting for the owner: placement of M0146-0162a (S2, no owner checks on most
  DDL); owner action M0146-0162c (TPC-H reference table owner).
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: units PASS; spotcheck PASS; acceptance arm PASS (values identical);
  sf025 PASS, 99/99 plans same; fire set not in scope; testport Subscription,
  dump, role and privilege families PASS; regress subscription 107 to 88.
- In-flight: none.
