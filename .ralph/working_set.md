# Working Set — loop end 2026-12-15 (M0149-0117 [x])

- Task: M0149-0117 done (banner item 0, data loss list). Nothing half-finished.
- Files: executor/{operators_ddl (execDropSubscription), context}.go;
  catalog/pubsub.go (DropSubscription); postmaster/{subscription_slot,
  subscription_refresh,dispatch,dispatch_extended}.go;
  testport/subscription_drop_failure_test.go.
- Key symbols: execDropSubscription, JournalSubscriptionRel,
  StopSubscriptionWorker, RecordSavepointUndo.
- Findings: reproduced: after a failed or rolled-back DROP SUBSCRIPTION and a
  restart the subscriber silently skipped every change, because the
  pg_subscription_rel rows were deleted by a hook that commits by itself.
  They now go in the DROP's own transaction.
- Rule: a registry hook that writes a catalog row in its own transaction must
  not be used for a change a user statement can roll back.
- Next step: banner item 0, M0149-0122 (CLUSTER and row-security state are lost
  at a restart; the apply worker's RLS check reads the lost flag). Reproduce
  first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040, -0042, -0044, -0046 (S2); owner action M0146-0162c. Most urgent:
  -0033, -0044, -0042, -0040, -0037, -0015, -0046.
- Nightly: AI-20261215-011341-001 (regress truncate) has an open task.
- Host: the nightly batch runs about 01:15 to 04:00; the acceptance arm and the
  sf025 sweep refuse to run during it.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0117.
- In-flight: none.
