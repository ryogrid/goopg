# M0149\-0068 — Port subscription/t/021\_twophase.pl: two\-phase logical replication

Status: 0068a \(publisher\) done 2026\-11\-29; 0068b \(subscriber\) open. Test: `TestPort_Subscription021TwoPhase`, gated by
`GOOPG_TAP_021` until 0068b lands. The goopg publisher → PG 18.3 subscriber pairing passes in full.

## 0068a — the goopg publisher decodes prepared transactions

PG references: logical.c \(CreateDecodingContext: `twophase &= slot two_phase || option given`, enabling sets
two\_phase\_at = start point\), pgoutput.c \(`two_phase` option, `*_prepare*` callbacks\), proto.c
\(`logicalrep_write_begin_prepare` / `_prepare` / `_commit_prepared` / `_rollback_prepared`\), decode.c
\(DecodePrepare\), reorderbuffer.c \(ReorderBufferPrepare / ReorderBufferFinishPrepared\).

- **Slot.** `Slot.TwoPhase` / `TwoPhaseAt` are stored at PG's ReplicationSlotPersistentData offsets and shown in
  `pg_replication_slots.two_phase` / `two_phase_at` \(new column\).
  - `CREATE_REPLICATION_SLOT … (TWO_PHASE)` sets them.
  - `ALTER_REPLICATION_SLOT name (TWO_PHASE b)` \(new; a PG subscriber sends it for ALTER SUBSCRIPTION SET
    two\_phase\) changes them.
  - `Slots.SetTwoPhase` writes the state file.
- **Session.** The walsender turns two\-phase decoding on when the slot has `two_phase` *or* START\_REPLICATION
  passes `two_phase 'on'` \(proto ≥ 3\). A PG subscriber sends the option only on the start that moves it from pending
  to enabled, and relies on the slot afterwards.
- **Decoder** \(`xlog/twophase_decode.go`\). The classifier now decodes `XLOG_XACT_PREPARE` \(gid, subxacts and
  prepare time from the two\-phase state\), and COMMIT / ABORT PREPARED with their `xact_time`.
  - PREPARE at or after two\_phase\_at: begin\_prepare, the changes, prepare. The changes are then dropped, but the
    reorder\-buffer entry stays so restart\_lsn cannot pass the transaction.
  - PREPARE before two\_phase\_at: skipped, and its COMMIT PREPARED replays it before commit\_prepared.
  - PREPARE at or below the resume point \(already sent\): not resent; commit\_prepared still goes out.
  - Finish of an unknown transaction: nothing.
  - Without two\-phase decoding, behaviour is as before: the transaction decodes at COMMIT PREPARED.
- **pgoutput** \(`pgoutput_twophase.go`\): the four messages, byte\-for\-byte PG's.

### Defects found on 021's path and fixed

- `CREATE_REPLICATION_SLOT … LOGICAL` stored no plugin. The state file derives the kind from the plugin, so after a
  publisher restart the slot came back as physical \("replication slot kind mismatch"\). It now uses
  `Slots.CreateLogical` with the connection's database.
- After a restart, a key inserted by a rolled\-back \(or crashed\) transaction blocked every later insert of it. The
  unique check consulted only the in\-memory aborted list, which a restart empties. Its aborted arm now uses
  `Manager.ClassifyXID`, which also reads clog, as `_bt_check_unique`'s dirty snapshot does.
- `ROLLBACK PREPARED ''` ran as a plain ROLLBACK, because the same\-backend shortcut matched `PreparedGid() == ""`
  on a connection with no prepared transaction. `connTxState` now has an explicit `isPrepared` flag.

Tests: TestDecoderTwoPhase, TestPgOutputTwoPhaseMessages, TestSlotStateKeepsTwoPhase.

## Open

- **0068b** — the goopg subscriber: CREATE / ALTER SUBSCRIPTION `two_phase`, subtwophasestate p → e, the receiver's
  `two_phase` option, and apply of begin\_prepare / prepare / commit\_prepared / rollback\_prepared \(gid
  `pg_gid_<subid>_<xid>`\).
- Ledger 2026\-11\-29:
  - stream\_prepare \(a streamed transaction that is then prepared\) is not sent;
  - prepared transactions are not origin\-filtered;
  - FAILOVER is parsed but not stored.
