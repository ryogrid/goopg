# M0149\-0065 — Port subscription/t/017\_stream\_ddl.pl: bytea assigned to a string column

Status: done 2026\-11\-29. Test: `TestPort_Subscription017StreamDDL` \(three pairings\).

## What 017 found

017 streams large transactions that mix `ALTER TABLE ... ADD COLUMN`, DML and `SAVEPOINT`s \(publisher
`logical_decoding_work_mem = 64kB`\). The publisher's `b` is `varchar`; the subscriber's `b` is `bytea`, and rows are
inserted as `sha256(i::text::bytea)`.

With a goopg publisher, both subscribers \(goopg and PG\) failed with `invalid input syntax for type bytea`, and the
apply worker restarted in a loop. A PG publisher passed.

The decoder was not at fault. The goopg publisher had **stored** wrong data:

- `INSERT INTO t (varchar_col) SELECT sha256(...)` stored the 32 raw digest bytes. PG stores the 66\-character
  byteaout text `\x4e07…`.
- The same happened for `INSERT ... VALUES ('\x01ff'::bytea)` and for UPDATE. An explicit `::varchar` cast was
  already correct.

pgoutput sent those raw bytes as the column's text, and the subscriber's `byteain` rejected them \(it accepted
the first small transaction only by chance\).

## PG behaviour

`transformAssignedExpr` → `coerce_to_target_type`: there is no pg\_cast entry from bytea to text, but an
automatic I/O conversion cast to a string type is allowed in assignment context \(`CoerceViaIO`: byteaout,
then the target's input function\). The result depends on `bytea_output`.

## goopg fix

goopg's planner adds no assignment cast to INSERT or UPDATE sources. The executor helper
`coerceRowForConstraintChecks` \(`operators_storage.go`\) is the shared point every write passes through: INSERT,
INSERT ... SELECT, UPDATE, upsert, MERGE and COPY.

- It had no arm for string columns, so `codec.coerceTextLikeDatum` copied a KindBytes Datum's raw bytes into the
  varlena.
- It now converts a bytea Datum headed for a text / varchar / char\(n\) / name column \(`isTextLikeColumnType`\)
  with `byteaOutMode(…, byteaOutputModeFromCtx(ctx))`, the same conversion the explicit cast uses.

Test: `TestByteaAssignedToTextColumnUsesByteaout` \(VALUES, INSERT ... SELECT, UPDATE; varchar, text, char\(8\)\).

## Open \(ledger 2026\-11\-29\)

- Assignment coercion is still done per kind in the executor, not by an assignment cast at plan time as PG does.
  Other source types stored into string columns were not audited.
