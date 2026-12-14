# Working Set — loop end 2026-12-14 (M0149-0069a2 [x])

- Task: M0149-0069a2 done (banner item 0, data loss list); with it M0149-0069a
  and M0149-0069 (022 stable 3 of 3, inventory port/yes). Nothing half-finished.
- Files: replication/{tablesync,tablesync_manager,applylauncher}.go;
  postmaster/{subscription_refresh,subscription_slot,tablesync_retry}.go;
  executor/{operators_ddl,context}.go (DropSubscriptionSlot hook).
- Key symbols: TableSyncConfig.SyncSlot, createSyncSlot, dropSlotAtPubNode,
  ApplyLauncher.HoldWorker, DropPublisherSyncSlots, tableSyncSlotName.
- Findings: a correct sync LSN was not enough. The apply worker ran during a
  copy and confirmed the skipped changes, so rows were lost. It is now held
  during copies; PG's catch-up from the sync slot is ledgered.
- Next step: banner item 0, M0149-0098 (an index key that fails to encode
  silently drops the row from the index). Read its entry first.
- Later in the same list: M0149-0117 touches execDropSubscription, which now
  also collects the unfinished tables (syncRels) before the registry drop.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040 (S2); owner action M0146-0162c. Most urgent: -0033 (triggers lost at a
  restart), -0040 (a renamed column with a CHECK breaks INSERT), -0037, -0015.
- Nightly: both AI-20261214 items have open tasks.
- Anomaly: the prev-loop check flags claude_output_2026-12-14_16-32-53 (1 KB, a
  session stopped as it started); nothing was in flight.
- Host: the dyigo session keeps the load at 40 to 50 at times. race-gate then
  exceeds internal/executor's 15 min limit (892 s measured, no race).
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0069a2.
- In-flight: none.
