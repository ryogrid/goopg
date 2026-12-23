# Partitioned tables of older goopg versions

goopg used to store the bounds of partitions in a form of its own, compared
them as text or integers, and had its own hash function. It now does all of this
as PostgreSQL 18 does. A data directory of an older version still opens and
works, but tables with partitions deserve a look, because older versions

- put rows into the wrong partition, mostly the default one, if the key was not
  an integer, if a key column had been renamed, or if a partition had been
  attached;
- accepted partitions that overlap or are empty;
- stored some bounds in a way that cannot be read again, such as
  `IN (1, NULL)` or a list of dates;
- stored rows in the partitioned table itself, where no query of PostgreSQL finds
  them, if the data directory had been made by PostgreSQL.

## What happens without doing anything

Every row is found, inserts and updates go to the right partitions, and hash
tables keep the old hash function. But tables in the old form are not pruned: a
query reads all partitions. The server log names them at each start:

```
WARN the partitions of "orders", "events" were made by an older version and are not pruned; "goopg check-partitions --convert" changes that
WARN partitioned table "log" has unusable partition bounds: partitions "log_1" and "log_2" overlap
```

Convert a table with an enum key before `ALTER TYPE ... RENAME VALUE`: the old
form has the names of the values, and rows for a partition with a renamed one are
refused after the next start.

A row that two overlapping partitions accept, or that an unreadable one may
accept, is refused (SQLSTATE 55000).

**There is no way back.** An older goopg cannot read partitions that this
version created, attached or converted, and would treat them as partitions
without a bound. Keep a copy of the data directory if you may want to return.

## Check and repair

Stop the server, make a copy of the data directory, then:

```
goopg check-partitions -D <data-directory>                    # only reports
goopg check-partitions -D <data-directory> --move --convert   # repairs
```

- `--move` moves misplaced rows into the partitions they belong to, and rows out of
  partitioned tables themselves.
- `--convert` writes keys and bounds in PostgreSQL's form, after which the table is
  pruned like any other, and corrects the column names that partitions and child
  tables have in the catalog after a rename in the parent. It notes in the catalog
  which tables have partitions or child tables; without that PostgreSQL finds none of
  their rows if it opens the directory. It builds the indexes of the system catalogs
  anew in which PostgreSQL would not find all rows, and stores for PostgreSQL the
  primary keys and what belongs to each table. For a hash table it
  also changes the hash function, so about (n-1)/n of the rows of n partitions
  move. They need their room twice until the next VACUUM.

`-U` names the superuser to work as, `postgres` if it is not given. The command
starts a server that nobody else can connect to. It treats each partitioned table
with everything below it in one transaction, so it can be interrupted and run
again. Triggers do not fire and foreign keys are neither checked nor followed, as
the rows only change their place. A table is not converted as long as it has
problems. The exit status is 0 if no problem is left, 1 if there is one, and 2
if the command failed.

What it cannot repair, it reports:

| Report | What to do |
|---|---|
| `partitions "a" and "b" overlap`, or a partition whose range is empty | `ALTER TABLE t DETACH PARTITION b`, attach it again with a bound that is free, or insert its rows into `t` and drop it; run the command again |
| `the bound of partition "a" cannot be read` | `ALTER TABLE t DETACH PARTITION a`, then `ATTACH PARTITION a FOR VALUES …` with the bound it should have |
| `duplicate key value violates unique constraint` | the row is in the right partition as well; delete one of the two |
| `is a foreign table, its rows were not checked` | compare the rows on the other server with the bound; a hash table with foreign partitions is not converted |
| `could not read the partition key` | the key uses an expression that goopg cannot read from a cluster of PostgreSQL; the rows can be read, but none can be added |

## Without stopping the server

This finds misplaced rows, in every database, with `psql`. Use the new goopg:
an older one does not give the constraints of default partitions.

```sql
SET constraint_exclusion = off;
SELECT format('SELECT %L AS partition, count(*) FROM ONLY %s WHERE NOT (%s) HAVING count(*) > 0',
              oid::regclass, oid::regclass, pg_get_partition_constraintdef(oid))
  FROM pg_class WHERE relispartition AND relkind = 'r' \gexec
```

This moves those of one partition. `root` is the topmost partitioned table, `c`
any column of it that is not generated, and the condition is what
`pg_get_partition_constraintdef` returns for the partition:

```sql
BEGIN;
SET LOCAL enable_partition_pruning = off;
SET LOCAL session_replication_role = replica;
UPDATE root SET c = c WHERE tableoid = 'partition'::regclass AND NOT (<condition>);
COMMIT;
```

The form of a table can only be changed by `check-partitions`, or by making the
table anew: create one with the same columns and partitions, fill it with `INSERT
INTO new SELECT * FROM old`, and rename it.

## Dump and restore

`pg_dump` loads each partition by its name. A row that does not belong there then
fails, and with it all rows of the partition. That concerns misplaced rows and
all hash tables in the old form. So either repair the data directory first, or use

```
pg_dump --load-via-partition-root ...
```

which sends every row through the partitioned table. Dump with the new version:
the old one does not write all bounds correctly. Tables whose columns were renamed in
a parent can only be dumped after `--convert`, and tables that
`check-partitions` still reports have to be repaired before.
