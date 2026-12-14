# Working Set — loop end 2026-12-14 (M0146-0205 [x])

- Task: M0146-0205 done (banner item 0, data loss list). Nothing half-finished.
- Files: postmaster/{copy,server,txn_verb,conn_tx}.go; storage/bufpool.go;
  executor/{operators_ddl,operators_tx,session}.go.
- Key symbols: handleQueryOrCopy, runInlineCopyFromStdin, invalidateSlot,
  waitForWriter, RecordCursorClose, runCursorClosesToDepth, truncateUndoFor.
- Findings: InvalidateRel did not wait for a bgwriter / checkpointer write, so a
  rolled-back TRUNCATE lost a page; InvalidateBlock must not wait (the writer
  itself calls it through Manager.OnBlockWritten). M0150-0007 is probably the
  same race; rerun its 59 cases.
- Next step: banner item 0, M0149-0001h1a25. Read its entry in fix_plan first.
- Waiting for the owner: placement of M0146-0162a, M0150-0007, -0009, -0013,
  -0014 to -0019, -0021 to -0029, -0031 to -0034, -0037 (S2); owner action
  M0146-0162c. Most urgent: -0033 (triggers lost at a restart), -0037 (COPY
  checks no foreign keys), -0015 (ADD COLUMN default leaves old rows NULL).
- Nightly: AI-20261214-013440-001 filed (flaky test, cause known); -002 is the
  open TestPort_RegressSuite/truncate task.
- Top-residual: n/a. Skip-rationale: n/a (item 0 selected).
- Gates run: see the commit message of M0146-0205.
- In-flight: none.
