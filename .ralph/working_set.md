# Working Set — loop end 2026-12-13 (P0-E15 [x])

- Task: P0-E15 done (banner item 0, data loss list). Nothing half-finished.
- Files: storage/{heap,prune,freeze,vm}.go; commands/vacuum/{vacuum,
  dead_items_pass}.go; access/transam/clog.go DidAbort; initdb/open.go (xact
  marker, startup sweep, hooks); executor/operators_index.go.
- Key symbols: storage.XidAborted, xminVisibleToAll, vacuum.FreezeCutoff,
  vacuum.Visibility, hotChainContinues, xidHooksOwner.
- Findings: the storage.Xid* hooks are process-wide; a closed cluster must
  uninstall them or the next test in the process is judged by its commit log.
- Next step: banner item 0, P0-E25 (after a restart, enum / composite / domain
  columns reload as text). Read its entry; the next entry in fix_plan (P0-E26)
  may concern the same reload.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, M0150-0009 and
  M0150-0013 (S2); owner action M0146-0162c.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of P0-E15.
- In-flight: none.
