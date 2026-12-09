# M0149-0035a — test\_decoding and SQL logical decoding

Shared prerequisite of `recovery/t/006_logical_decoding.pl` (M0149-0035)
and `010_logical_decoding_timelines.pl` (M0149-0036). Both create
`test_decoding` slots and read them through
`pg_logical_slot_{get,peek}_changes` and `pg_recvlogical`.

Path-to-TAP: 006 ← M0149-0035a. 006 line 30 creates the slot, and lines
66 and 94 decode it.

## Slice 1: the plugin and the text SQL functions (2026-12-10)

**Plugin.** `xlog.TestDecoding` (`internal/access/transam/xlog/test_decoding.go`)
is contrib/test\_decoding as an `OutputPlugin` + `MessagePlugin`.

- `pg_decode_startup`:
  - Options `include-xids` (default on), `include-timestamp` and
    `skip-empty-xacts` are parsed with `parse_bool`'s accepted
    spellings; an option given without a value means true.
  - `force-binary`, `only-local`, `include-rewrites` and `stream-changes`
    are parsed but have no effect (ledgered).
  - The errors are PG's: 22023 `could not parse value "x" for parameter
    "p"` and `option "p" = "v" is unknown`.
- `pg_decode_begin_txn` / `pg_decode_commit_txn` print `BEGIN [xid]` /
  `COMMIT [xid]`. Under `skip-empty-xacts`, BEGIN is held back until the
  first change, truncate or transactional message.
- `pg_decode_change` prints `table <schema>.<rel>: INSERT|UPDATE|DELETE:`
  followed by `tuple_to_stringinfo`:
  - each column as ` name[format_type]:value`;
  - `quote_identifier` for names (`sqlkeywords.QuoteIdentifier`);
  - `print_literal`: numbers bare, `B'…'` for bit strings, `true` /
    `false` for booleans, everything else single-quoted with quotes
    doubled.
  - Values are the text output pgoutput's text-mode tuple already
    produces (`encodePgoTupleMasked`).
  - Old tuples skip NULLs and keep only the replica identity: goopg logs
    the whole old row, so `encodePgoOldTuple`'s key-only masking stands in
    for `ExtractReplicaIdentity`.
- `pg_decode_truncate` prints `table a, b: TRUNCATE: restart_seqs cascade`
  or `(no-flags)`; `pg_decode_message` prints `message: transactional: N
  prefix: p, sz: n content:…`.
- Relations: user relations only (`RelationIsLogicallyLogged`). There is
  no publication filter.

**SQL functions.** `pg_logical_slot_get_changes` / `peek_changes` (text
`data`) join the binary pair as builtin FROM-clause SRFs (executor,
planner and column tables). `Handler.SQLSlotChanges` takes a `binary`
flag:
- A `test_decoding` slot builds the text plugin. The decoder's
  write-location hook (`ctx->write_location`) stamps each row's LSN: the
  first record for BEGIN, the change's own LSN, the commit record for
  COMMIT.
- A text function on a pgoutput slot fails as PG does. pgoutput's startup
  first wants `proto_version` and `publication_names` (`option "…"
  missing`); then `logical decoding output plugin "pgoutput" produces
  binary output, but function "pg_logical_slot_get_changes(name,pg_lsn,integer,text[])"
  expects textual data`.

`pg_create_logical_replication_slot` accepts `test_decoding`.

**Oracle test.** `TestPort_TestDecodingSQLMatchesPG` runs the same script
on PG 18.3 (the `tmp/pg183-inj` toolchain, which has test\_decoding) and on
goopg, and compares every result byte for byte. The script covers:
- INSERT / UPDATE (REPLICA IDENTITY FULL old-key) / DELETE (FULL and
  primary key), NULLs, booleans, numeric, varchar and quotes;
- a quoted mixed-case table, TRUNCATE, and transactional and
  non-transactional messages;
- `include-xids` off / default (the xid column matches the text),
  `skip-empty-xacts`;
- both option errors, the pgoutput-through-text-function error, and get
  consuming the changes.

## Remaining slices

1. **Builtin SRFs in the select list.** 006 runs
   `SELECT pg_logical_slot_get_changes('test_slot', NULL, NULL);` (a
   record per row). goopg resolves builtin SRFs (pg\_ls\_dir,
   pg\_stat\_file, the slot-change functions) only in FROM; in a select
   list they fail with "function … does not exist".
2. **pg\_recvlogical.** The walsender accepts only pgoutput
   (`internal/replication/walsender.go` CREATE\_REPLICATION\_SLOT /
   START\_REPLICATION); test\_decoding must stream its text rows as
   XLogData.

Ledgered: `include-timestamp`'s `(at …)` suffix (the decoder passes no
commit time); the no-effect options; prepared-transaction callbacks;
`format_type_be` for non-built-in types (the type name is printed); and
pgoutput's missing-option checks, which still run only on the text-function
path.
