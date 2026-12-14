# Working Set — loop end 2026-12-14 (M0149-0001h1a25 [x])

- Task: M0149-0001h1a25 done (banner item 0, data loss list), for DDL in
  general. Also closes M0150-0027 and M0150-0034. Nothing half-finished.
- Files: catalog/{undo_journal,catalog,routines,pubsub}.go;
  executor/{ddl_catalog_undo,operators_ddl,operators_tx,operators_sequence,
  session}.go; postmaster/{txn_verb,dispatch_extended}.go; transam/subxact.go;
  initdb/catalog_heap_reload.go (pg_ts_config_map).
- Key symbols: InMemory.WithUndo, catalogLock, recordCatalogChanges,
  TrackRelations, Track, saveSequences, abortExplicitBlock, ChildXids.
- Rule for new code: a new registry map needs a line in captureRegistries (a
  test fails otherwise); a statement that changes an object in place needs
  Track or altersRelationsInPlace.
- Next step: banner item 0, M0149-0069a2 (022 pg18-B-goopg-A-C insert_exists
  loop). It failed once in this loop's testport run (1 of 2), so it reproduces.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0026, -0028, -0029, -0031 to -0033, -0037, -0039,
  -0040 (S2); owner action M0146-0162c. Most urgent: -0033 (triggers lost at a
  restart), -0040 (a renamed column with a CHECK breaks INSERT), -0037, -0015.
- Nightly: both AI-20261214 items have open tasks.
- Host: at 13:35 the user slice hit its process limit (about 32000 then, 84713
  now); the claude-diygo screen session held 31682 of them, this one 1062 at most; every fork failed for some minutes. A testport run with
  0.00s failures means that, not a regression.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0149-0001h1a25.
- In-flight: none.
