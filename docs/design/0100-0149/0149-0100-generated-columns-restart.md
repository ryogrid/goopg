# M0149-0100 — generated columns survive a restart

Status: done (2026-12-14). This is a correctness fix (S2), not plan-parity work. No planner change.

## The defect

After a restart a generated column was an ordinary one: `INSERT` stored NULL in it and accepted a value for it, and logical replication
published it as a plain column. Two halves were missing:

- `syncTableToCatalogHeap` wrote a `pg_attrdef` row only for a column with a DEFAULT, not for a generation expression.
- The reload ignored `pg_attribute.attgenerated`.

## What goopg does now

`pg_attrdef.adbin` of a generated column holds its expression as SQL text, exactly as the column keeps it in memory, so the text after a
restart is the text before it. The reload takes `GeneratedAlways` and `GeneratedVirtual` from `attgenerated` and, for such a column, the
expression instead of a DEFAULT from its `pg_attrdef` row (`loadColumnDefaultsFromHeap`). `ALTER TABLE` and `DROP COLUMN` need nothing
new: they write all of a table's rows again.

**Clusters written by an older goopg** have no row for their generated columns, so the expression is lost. The server logs a warning for each
such column at startup, as PG does for a missing row. The column refuses explicit values and gets NULL until it is created again.

A real PG 18.3 started on a goopg data directory reads STORED columns as before. It cannot compute a new value (`unrecognized token`),
because the text is not a `pg_node_tree`; before, the row was missing and it failed as well.

## Found alongside, not restart problems

- M0150-0044: most generation expressions give NULL, `ADD COLUMN ... GENERATED` makes an ordinary column, `SET` / `DROP EXPRESSION` do nothing,
  and a quoted column name in the expression loses its quotes.

## Checks

`TestPort_GeneratedColumnsSurviveRestart`, on goopg and PG 18.3, in two databases and over two restarts: STORED, VIRTUAL, after `ALTER TABLE`
and `DROP COLUMN`, `LIKE INCLUDING ALL`, and a partition with its own expression.
