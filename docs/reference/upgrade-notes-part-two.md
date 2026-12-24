# Data directories of older goopg versions: tables, indexes, triggers

This version opens a data directory of an older one without a conversion. But
older versions made mistakes in `ALTER TABLE`, in partitioned indexes and in
the catalog that are in the data directory now. Where the server can tell, it
repairs them or writes a WARNING at start. The rest needs a look: read the
WARN lines of the first start, then go through the sections below. Partition
bounds are in [partition-upgrade.md](partition-upgrade.md).

Keep a copy of the data directory. An older version must not open a directory
that this one has written to.

An index that a WARNING calls "not used" or "invalid" is left out of queries, so
results are right; what is missing until the repair is speed and, for unique
indexes, the check of new rows. Mistakes that the server cannot see can give wrong
results until they are repaired, above all [empty indexes](#after-alter-column--type-reindex).

## Overview

This lists the indexes with their columns. Look for unique indexes and primary
keys that are missing, name the wrong column, or are not valid:

```sql
SELECT i.indrelid::regclass AS "table", i.indexrelid::regclass AS "index",
       i.indisvalid AS valid, pg_get_indexdef(i.indexrelid)
FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
WHERE t.oid >= 16384 AND t.relkind IN ('r', 'p', 'm') ORDER BY 1, 2;
```

And these are the tables without a primary key:

```sql
SELECT c.oid::regclass AS "table" FROM pg_class c
WHERE c.relkind IN ('r', 'p') AND c.oid >= 16384 AND NOT EXISTS
  (SELECT FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'p')
ORDER BY 1;
```

Run both in every database. Before a unique index is built again, the
duplicates have to go. For a key `id` of `orders`:

```sql
SELECT id, count(*) FROM orders GROUP BY id HAVING count(*) > 1;
```

`REINDEX` and `ADD PRIMARY KEY` stop at the first duplicate, so nothing is lost
by trying: `could not create unique index "orders_pkey"`,
`Key (id)=(77) is duplicated.`

## After ALTER COLUMN ... TYPE: REINDEX

`ALTER TABLE ... ALTER COLUMN ... TYPE` left **all** indexes of the table empty,
also those on other columns. Queries through them found no old rows, and
primary keys and unique constraints accepted duplicates.

```
WARN the indexes of a table are not used because a column type was changed without rebuilding them; repair them with REINDEX TABLE table=public.orders
```

The server notices this only if the new type needs another operator class, as
`int` to `bigint` does; `varchar(10)` to `varchar(20)` or `text` leaves no trace.
So run this for each table whose column types were ever changed or, if that
is not known, for the whole database:

```sql
REINDEX TABLE orders;      -- one table
REINDEX DATABASE mydb;     -- everything, while connected to mydb
```

## Unique indexes over calls of your own functions

Older versions let duplicates into a unique index over an expression that calls
a function made with `CREATE FUNCTION`, such as `CREATE UNIQUE INDEX ON t
(norm(name))`: only `CREATE INDEX` itself and `ON CONFLICT` with that index as
its target looked for them. An `INSERT` or `UPDATE` did not. This version checks
every row. It does not look for old duplicates. This finds the indexes:

```sql
SELECT i.indrelid::regclass, i.indexrelid::regclass, pg_get_indexdef(i.indexrelid)
FROM pg_index i WHERE i.indisunique AND i.indexrelid >= 16384 AND i.indkey::text ~ '\m0\M';
```

`REINDEX INDEX` of such an index fails with `could not create unique index` and
names the key if there is a duplicate. Remove the duplicates, then repeat it.

## CHECK constraints

Older versions let rows in that break a `CHECK` constraint, and wrote some
constraints down wrongly:

- `CHECK` constraints of partitions were not tested for rows written through
  the partitioned table.
- A `CHECK` in `CREATE TABLE ... PARTITION OF` was saved without the quotes of
  its strings: `CHECK (k = 'a')` became `k = a`, a comparison with column `a`.
  This version tests the constraint as it was saved, so it refuses correct rows,
  or every row with `operator does not exist` or `column does not exist`.

This shows the constraints. Look for strings without quotes:

```sql
SELECT conrelid::regclass AS "table", conname AS "check",
       pg_get_expr(conbin, conrelid) AS "expression"
FROM pg_constraint WHERE contype = 'c' ORDER BY 1, 2;
```

Replace the wrong ones. `ADD CONSTRAINT` also tests the rows that are there:

```sql
ALTER TABLE orders_2026 DROP CONSTRAINT state_ok;
ALTER TABLE orders_2026 ADD CONSTRAINT state_ok CHECK (state <> 'x');
```

Then this counts the rows that break a constraint, table by table (run it with
`psql`, in every database):

```sql
SET constraint_exclusion = off;
SELECT format('SELECT %L AS "table", %L AS "check", count(*) AS "rows" FROM ONLY %s WHERE NOT (%s)',
              conrelid::regclass, conname, conrelid::regclass, pg_get_expr(conbin, conrelid))
FROM pg_constraint WHERE contype = 'c' AND conrelid <> 0
\gexec
```

Two more defects are corrected in this version. A `CHECK` on a `char(n)` column saw
only the first character of the value, so `CHECK (k = 'a')` accepted `'axx'`; the count
above finds such rows. And an unnamed `CHECK` in `CREATE TABLE ... PARTITION OF` was
dropped without a message: it is not in the first list and has to be added again with
`ALTER TABLE ... ADD CHECK`.

## Indexes on serial columns

```
WARN an earlier version of the server recorded a wrong collation for indexes on serial columns; run REINDEX INDEX on each. Until then the first use of such an index reads all of it indexes="public.inv_pkey shop.cust_pkey"
```

After a restart the older version compared the keys of these indexes as text, so
that `10` came before `9`. This version reads the whole index at its first use. If
the order is right it uses the index. If not, a second WARNING names
it, and inserts and updates that need a new entry in it are refused. Run
`REINDEX INDEX` for **every** index named, not only for those of the second
WARNING: it corrects the catalog row, and the check at each start ends.

```sql
REINDEX INDEX inv_pkey;
```

**Standbys.** A standby cannot run REINDEX. It checks such an index once, at its
first use. If the primary still runs the older version, it may put entries in the
wrong place after that, and the standby does not notice; queries on it can then
miss rows. So upgrade the primary too, run REINDEX there, and restart the standby
when it has replayed that. Do not run queries on an upgraded standby of a primary
that has not been upgraded.

## Rows locked by several transactions

A row that is locked by several transactions, or locked and then changed by one
transaction and its savepoint, has a number that stands for all of them. The older
version kept their list only in memory. After a restart nobody knew what the number
meant, and such a row could be **hidden although it was never deleted**.

The first start looks for these rows. For that it reads every table of every
database once, but no indexes unless something is found. A table of 1 GB took 0.5 s
from memory and 2 s from an SSD; a slow disk needs the time to read all tables. The server
accepts connections only after that. If the start is interrupted, or the server
crashes before its next checkpoint, the next start does all of it again. A standby
does not do this; it gets the check when it is promoted and started again.

- Rows that were only locked, and rows with a newer version, are repaired without a message.
- Rows whose update was rolled back are visible again:

```
WARN rows of a rolled back update were hidden, because their MultiXactId was not saved, and are visible again; check the table's unique indexes table="public.p (base/5/16386)" rows=100 ctids="(0,201)-(0,226) (1,1)-(1,74)"
```

- A row without a newer version was either deleted, or its update was rolled back and
  the new version is gone. If an index has given up its entry, the row was deleted and
  stays so. Otherwise nothing tells the two cases apart, and the row is **visible
  again, even if it had been deleted**:

```
WARN rows were hidden because their MultiXactId was not saved; it is not known whether they were deleted, and they are visible again; check them table="public.p (base/5/16386)" rows=100 ctids="(1,75)-(1,174)"
```

The message names each row once, by its place in the table; `(1,75)-(1,174)` are all rows
from 75 to 174 on page 1. Keep it, because later starts do not repeat it. Look at the
rows before you change the table, since an update moves them:

```sql
SELECT ctid, * FROM p WHERE ctid >= '(1,75)' AND ctid <= '(1,174)';
DELETE FROM p WHERE ctid >= '(1,75)' AND ctid <= '(1,174)';   -- if they had been deleted
```

While a row was hidden, another with the same key could be inserted. So after either
message look for duplicate keys and run `REINDEX TABLE p`, which stops at the first one.

## Rolled back rows after a million transactions

After a VACUUM and more than about a million transactions, the older version could
remove the commit log (`pg_xact`) of transactions that a table still needed, if that
table had never been vacuumed. A row that was inserted and rolled back then became
**visible**, and a row whose DELETE or UPDATE was rolled back became **hidden**. This version
keeps the log as long as a table needs it, but it cannot bring back what is gone.

It may have happened if `pg_xact` in the data directory has no file `0000`. Then look
for rows that should not be there in the tables that autovacuum never touched, and
compare them with a backup if there is one.

The first start computes `datfrozenxid` again. If the cluster has had more than 200
million transactions, autovacuum then reads all tables of all databases once.

## Keys lost by DROP COLUMN

`DROP COLUMN` moved the columns behind the dropped one but not the column
numbers of the indexes. After a restart a primary key or an index was gone or on
another column. REINDEX does not help here, as the definition is wrong.

```
WARN an index is not used because an earlier DROP COLUMN left it on the wrong columns; look for duplicate keys and create it again index=item_pkey table=public.item primary=true unique=true columns=""
```

The WARNING covers indexes whose numbers do not fit the table. If they fit another
column by chance there is none; the overview above shows it. For each such table,
look for duplicates in the columns that should be the key, remove them, drop the
wrong index if the overview lists it, and create the right one:

```sql
SELECT sku, count(*) FROM item GROUP BY sku HAVING count(*) > 1;
ALTER TABLE item ADD PRIMARY KEY (sku);
ALTER TABLE part2 ADD UNIQUE (ref);
```

Column privileges (`\dp` in psql) and extended statistics (`\dX`) used the same
numbers. Compare them for tables that lost a column.

## Partitions without an index

An index of a partitioned table was forgotten at a restart, and partitions created
after that have no index. `ALTER TABLE ... ADD PRIMARY KEY` or `ADD UNIQUE` on a
partitioned table did not reach the partitions that existed. In both cases
duplicates were accepted:

```
WARN indexes of partitioned tables are invalid because an earlier version of the server did not create them on all partitions; look for duplicate keys and attach an index for each partition named indexes="public.ev_pkey (public.ev2)"
```

Until it is repaired, the named partitions **go on accepting duplicates**, and
`ON CONFLICT` and foreign keys that refer to the table are refused. Look for
duplicates and remove them. Then drop the constraint and add it again in one
statement; that builds the index in all partitions:

```sql
SELECT id, count(*) FROM ev GROUP BY id HAVING count(*) > 1;

ALTER TABLE ev DROP CONSTRAINT ev_pkey, ADD PRIMARY KEY (id);
ALTER TABLE ev DROP CONSTRAINT ev_ref_key, ADD CONSTRAINT ev_ref_key UNIQUE (id, ref);
```

If duplicates are left, the statement fails with `could not create unique index
"ev2_pkey"` and changes nothing.

For a plain index, or to go partition by partition, give each named partition its
index. The parent's becomes valid with the last one:

```sql
-- primary key, or ADD CONSTRAINT ... UNIQUE (...) for a unique constraint
ALTER TABLE ev2 ADD PRIMARY KEY (id);
ALTER INDEX ev_pkey ATTACH PARTITION ev2_pkey;

-- a plain index ev_d of ev
CREATE INDEX ev2_d ON ev2 (d);
ALTER INDEX ev_d ATTACH PARTITION ev2_d;
```

Do this before the data goes anywhere else. `pg_dump` writes the constraint with
`ALTER TABLE ONLY`: a restore, also in PostgreSQL, gives the same invalid constraint without
an error message. A PostgreSQL that opens the directory itself shows such a
table as empty until then, even after `check-partitions --convert`.

This lists what is still to be done:

```sql
SELECT indrelid::regclass AS "table", indexrelid::regclass AS "index"
FROM pg_index WHERE NOT indisvalid;
```

## Indexes with gin, gist, spgist and brin

goopg keeps the definition of these indexes and does not use them for queries.
After a restart the older version took them for btree indexes, and queries on the
table could fail with `short read at block`. This is right without a repair.

## Columns added with a computed default

`ADD COLUMN` with a default that is not a constant, such as `random()`,
`clock_timestamp()` or `nextval()`, and with `GENERATED` or `serial`, left NULL in the
rows that existed. Constraints in the same statement were partly not recorded.
The values cannot be found out later; compare and fill them:

```sql
SELECT count(*), count(token), count(at) FROM inv;
UPDATE inv SET token = md5(random()::text) WHERE token IS NULL;
UPDATE inv SET at = clock_timestamp() WHERE at IS NULL;
```

Check with `\d inv` that `NOT NULL`, `CHECK`, `GENERATED` and `IDENTITY` are there. Add
missing constraints with `ALTER TABLE`, and drop and add a generated or identity
column again.

## Defaults that were not stored

The older version could not store some defaults and said nothing: those with
`IN`, `= ANY`, `ILIKE`, `SIMILAR TO`, `^`, `->`, `extract()`, an array element or an
interval of several units, and functions in a schema whose name needs quotes.
They worked until the restart; after it, new rows **got NULL**. The functions are
found again. For the others the text is lost, and an INSERT that needs one now fails:

```
WARN default of a column cannot be read; an INSERT that needs it fails until it is set again with ALTER TABLE ... ALTER COLUMN ... SET DEFAULT relation=public.inv column=kind err="..."
ERROR:  the default of column "kind" of table public.inv cannot be read
```

Set each default again and look for the rows without a value:

```sql
ALTER TABLE inv ALTER kind SET DEFAULT ('a' IN ('a', 'b'));
SELECT count(*) FROM inv WHERE kind IS NULL;
```

A default with a cast lost its length: `'abcdef'::varchar(3)` in a `text` column
became `'abcdef'`. `\d inv` shows the defaults; compare those with a cast.

## Sequences of serial and identity columns

Outside the schema `public` the definition of such a sequence was not stored. It
is created again at start:

```
WARN an earlier version of the server did not store the definition of sequences outside the schema public; each goes on after the largest value of its column, with the default options sequences=shop.cust_id_seq
```

Values above the largest one that were used and deleted may come again. Options such
as `INCREMENT` have to be set again with `ALTER SEQUENCE`.

If rows are inserted directly into a partition whose parent has a serial column,
the partition needs the default too:

```sql
ALTER TABLE p1 ALTER id SET DEFAULT nextval('p_id_seq');
```

## Privileges and the options of views

These statements lasted only until the restart, and what they protected was open
after it. Repeat them where they were used:

- `ALTER VIEW ... SET (security_barrier)`, `security_invoker` and `check_option`,
  and `ALTER TABLE ... SET (...)`. Without `security_invoker` a view reads its
  tables with the rights of its owner again.
- `ALTER DEFAULT PRIVILEGES`. Objects created after the restart do not have the
  privileges, or still have those that were to be revoked. `REVOKE ... FROM PUBLIC`
  on functions and types never had an effect: revoke it from the existing ones too.
- `GRANT ... ON PARAMETER`.

`GRANT` on a database gave `PUBLIC` the right to connect and to create temporary
tables back after it had been revoked, `GRANT` and `REVOKE` on a range type did
nothing, and `CREATE OR REPLACE VIEW` removed all privileges on the view. Look at
`\l`, `\dT+` and `\dp`:

```sql
SELECT relname, relowner::regrole, relacl, reloptions FROM pg_class
WHERE oid >= 16384 AND relkind = 'v' ORDER BY 1;
SELECT datname, datacl FROM pg_database;
```

`DROP ROLE` did not notice privileges on schemas, functions, types and databases.
A later role with the same name has them. It is refused now with `some objects
depend on it`; `DROP OWNED BY` the role removes them.

`CREATE OR REPLACE VIEW` is refused now, as in PostgreSQL, when it drops, renames or
changes the type of a column. Scripts that relied on it need `DROP VIEW` first.

## USAGE on schemas

A role needs `USAGE` on a schema to use what is in it, as in PostgreSQL. This was
not checked: a role with `SELECT` on a table could read it without `USAGE`.
Statements of roles that are not superusers can fail now:

- `permission denied for schema s` when the statement names the schema.
- `relation "t" does not exist`, or the same for a function or a type, when the
  schema is in `search_path`. A schema without `USAGE` is skipped there, so that a
  table of the same name in a later schema is found instead.
- `no schema has been selected to create in`, for `CREATE` without `USAGE`.

Views, defaults and constraints do not need it for what they use, and functions
with `SECURITY DEFINER` need it for their owner. Everybody has `USAGE` on
`public`, `pg_catalog` and `information_schema` unless it was revoked.

This lists the schemas that a role has privileges in, but cannot use:

```sql
SELECT DISTINCT n.nspname, r.rolname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace CROSS JOIN pg_roles r
WHERE c.oid >= 16384 AND c.relkind IN ('r', 'v', 'm', 'p', 'f', 'S')
  AND CASE c.relkind WHEN 'S' THEN has_sequence_privilege(r.oid, c.oid, 'USAGE, SELECT, UPDATE')
      ELSE has_table_privilege(r.oid, c.oid, 'SELECT, INSERT, UPDATE, DELETE') END
  AND NOT has_schema_privilege(r.oid, n.oid, 'USAGE');
```

`GRANT USAGE ON SCHEMA s TO role` gives it.

## Functions and types that were made in pg_temp

Every role that can connect could make objects that lasted for everybody: a function,
procedure, aggregate, operator or domain with `pg_temp` in its name stayed in the
catalogs after the session, and with the next restart it was in `pg_catalog`, where all
sessions, also those of superusers, find it without a schema. Now such objects belong to
their session, need the `TEMP` privilege on the database, and go away with the session.

The first start drops what is left there, with a warning for each:

```
WARN dropped an object that a session left in its temporary schema object="function abs(int8)" oid=16402 owner=joe database=postgres
```

A function, operator or type in `pg_catalog` stays if it belongs to an extension, or if
its owner is a superuser or has `CREATE` on `pg_catalog`. A type that a table or another
object uses stays too, with the warning `type in pg_catalog was made in a temporary schema`.
**An owner in these warnings who is not trusted is a reason to look closer**: statements of
other roles may have run the function. This lists the functions and types with the old
version, before the upgrade (it shows the operators as those of `public`), and with this
version what has stayed. Run it in every database:

```sql
SELECT 'function' AS kind, oid::regprocedure::text AS name, proowner::regrole AS owner
FROM pg_proc WHERE oid >= 16384 AND pronamespace = 'pg_catalog'::regnamespace
UNION ALL
SELECT 'operator', oprname, oprowner::regrole FROM pg_operator o WHERE oid >= 16384
  AND NOT EXISTS (SELECT FROM pg_namespace n WHERE n.oid = oprnamespace AND nspname <> 'pg_catalog')
UNION ALL
SELECT 'type', typname, typowner::regrole FROM pg_type t WHERE oid >= 16384 AND typtype <> 'p'
  AND NOT EXISTS (SELECT FROM pg_namespace n WHERE n.oid = typnamespace AND nspname <> 'pg_catalog');
```

What the server cannot tell apart is left to you:

- Composite and range types, collations and text search objects of `pg_temp` were written
  as objects of `public`. Drop those that nobody knows.
- Defaults, checks, policies, indexes and views can name a function of `pg_temp`. They fail
  with `schema "pg_temp" does not exist` or `function pg_temp.f(integer) does not exist`. A
  session that has a function of this name in its own `pg_temp` runs that one, **so replace
  such a policy at once**:

```sql
SELECT 'policy' AS kind, polname::text AS name, polrelid::regclass::text AS "table" FROM pg_policy
WHERE coalesce(pg_get_expr(polqual, polrelid), '') || coalesce(pg_get_expr(polwithcheck, polrelid), '') LIKE '%pg_temp.%'
UNION ALL
SELECT 'constraint', conname, conrelid::regclass::text FROM pg_constraint
WHERE contype = 'c' AND pg_get_constraintdef(oid) LIKE '%pg_temp.%'
UNION ALL
SELECT 'default', '', adrelid::regclass::text FROM pg_attrdef WHERE pg_get_expr(adbin, adrelid) LIKE '%pg_temp.%'
UNION ALL
SELECT 'index', indexrelid::regclass::text, indrelid::regclass::text FROM pg_index
WHERE indexrelid >= 16384 AND pg_get_indexdef(indexrelid) LIKE '%pg_temp.%'
UNION ALL
SELECT 'view', oid::regclass::text, '' FROM pg_class
WHERE oid >= 16384 AND relkind IN ('v', 'm') AND pg_get_viewdef(oid) LIKE '%pg_temp.%';
```

- Triggers, event triggers, casts, aggregates and operators whose function was dropped
  fail with a message that names it. Drop them.

This version refuses to make permanent objects that use a function, operator or type of
`pg_temp`; PostgreSQL makes them and drops them with the session. Casts, collations,
conversions, operator classes and text search objects in `pg_temp` are refused as well, and
a temporary type cannot have the name of a permanent one.

## Other statements that did not last

- **Triggers** were not stored: after a restart they were gone. Create them again.
  A trigger whose function does not exist, or is one that goopg does not have
  (`tsvector_update_trigger`, `suppress_redundant_updates_trigger`), now raises an
  error when it fires; before, it did nothing.
- **Comments**, **rules** and languages made with `CREATE LANGUAGE` were not stored
  either. Give them again. goopg stores and dumps rules, but does not apply them to
  queries.
- **Casts** from or to composite types and enums were stored as casts from or to
  `text`. `SELECT oid, castsource::regtype, casttarget::regtype, castfunc::regprocedure
  FROM pg_cast WHERE oid >= 16384;` shows them; drop each as it is listed, for example
  `DROP CAST (text AS text);`, and create it again. A cast with a function is stored
  and dumped, but the function is not called.
- `ALTER TABLE ... SET SCHEMA` was undone by a restart. Check where such tables are:
  `SELECT schemaname, tablename FROM pg_tables WHERE tablename = 'mv1';`
- Tables that showed every column twice after `ALTER SEQUENCE ... RENAME` are read
  correctly again.
- A directory that the older version could not start after UPDATE, then DROP or
  TRUNCATE of the same table, and a crash, starts with this one.

## Views: INSTEAD OF triggers, domain defaults, column names

Older versions accepted `CREATE TRIGGER ... INSTEAD OF` on a view, never fired it and
forgot it at the next restart, like other triggers. An INSERT, UPDATE or DELETE on such
a view changed the table below it directly, or was refused for a view with a join or the
like. `MERGE INTO` any view reported success and changed nothing.
Create the triggers again: they fire now. Until then the views behave like views without
a trigger. What the triggers should have done, such as log rows or counters, is missing
for the changes made before.

- A column of a domain with a DEFAULT got NULL when an INSERT left it out. It now
  gets the default. Rows that have NULL there stay as they are.
- `SET a[1] = x, a[2] = y` in one UPDATE kept only the last of the assignments.
- A view made with `SELECT t.*, ...` could have the name of an output column on the
  wrong column. `CREATE OR REPLACE VIEW` with the same query corrects it.

## GENERATED ALWAYS columns take no values

Older versions stored any value that an INSERT or UPDATE had for a column that is
`GENERATED ALWAYS AS IDENTITY`. Now, as in PostgreSQL, this is an error (428C9),
except with `INSERT INTO t (id, ...) OVERRIDING SYSTEM VALUE VALUES ...`, which older
versions did not know. `COPY FROM` takes the values as before. The same error
comes for `INSERT INTO t SELECT ...` without a list of columns when the query has a
value for a generated column; older versions skipped that column and put the values
into the wrong ones. Rows with such values can have duplicates:

```sql
SELECT id, count(*) FROM t GROUP BY id HAVING count(*) > 1;
```

## ALTER COLUMN forms that did nothing

These statements reported success in older versions and changed nothing:

- `ALTER TABLE t ALTER COLUMN c ADD GENERATED ... AS IDENTITY`, `SET GENERATED ...`,
  `SET` of a sequence option, `RESTART` and `DROP IDENTITY`
- `ALTER TABLE t ALTER COLUMN c SET EXPRESSION AS (...)` and `DROP EXPRESSION`

They work now. Any other words after the name of the column, which were accepted too, are
a syntax error. A migration that used one of these statements has to be repeated.
Generated columns still have the values and the expression from before it. To see what a
column is:

```sql
SELECT attrelid::regclass, attname, attidentity, attgenerated, pg_get_expr(adbin, adrelid)
FROM pg_attribute LEFT JOIN pg_attrdef ON adrelid = attrelid AND adnum = attnum
WHERE attrelid >= 16384 AND attnum > 0 AND (attidentity <> '' OR attgenerated <> '');
```

`pg_dump` writes identity columns with `ADD GENERATED ... AS IDENTITY (SEQUENCE NAME ...)`,
which older versions refused as a syntax error, so such a dump could not be loaded into
goopg.

- An identity column with a negative increment had no values. It works now.
- Wrong options of `CREATE SEQUENCE` and `ALTER SEQUENCE` have the SQLSTATE 22023 as in
  PostgreSQL; it was 22003.

## ALTER TABLE ... INHERIT and NO INHERIT

Older versions kept what these statements change in memory only. After a restart a query
of the parent **left out the rows** of a table added with `INHERIT`, and returned the rows
of a table removed with `NO INHERIT` again. The new version finds the directory in that
state and cannot know what was meant. Compare this list with what you expect, and repeat
the statement where it differs:

```sql
SELECT inhparent::regclass AS parent, inhrelid::regclass AS child
FROM pg_inherits JOIN pg_class ON oid = inhparent WHERE relkind = 'r' ORDER BY 1, 2;
```

`INHERIT` also added the columns that the child lacked. It is an error now, as in
PostgreSQL, when a column is missing, has another type or lacks the parent's NOT NULL,
and `NO INHERIT` is an error when the table is not a child.

## Databases other than postgres

In every database but `postgres`, older versions silently skipped some work:

- **Constraint triggers that are `INITIALLY DEFERRED` were not run at COMMIT.** What such a
  trigger should have refused is stored. To find them, in each database:

  ```sql
  SELECT tgrelid::regclass, tgname, tgfoid::regproc FROM pg_trigger
  WHERE tgdeferrable AND NOT tgisinternal;
  ```

- Temporary tables with `ON COMMIT DELETE ROWS` or `ON COMMIT DROP` kept their rows.
- Inherited columns could be dropped, renamed or given another type in one child or
  partition only.
- `pg_get_constraintdef`, `pg_indexes_size` and `satisfies_hash_partition` gave NULL or
  an error.

## Rows that an index-only scan should not return

The older version did not clear the all-visible mark of a page when a row was changed
by a statement with parameters (the extended query protocol, which most drivers use) or
by a subscription. After a VACUUM, index-only scans could then return deleted rows
and leave out new versions of rows. This version keeps the mark correct, but it does not
repair marks that are already wrong, and neither does a plain `VACUUM`. Run this once
in every database:

```sql
VACUUM (DISABLE_PAGE_SKIPPING);
```

## Logical replication

**Publishers need `wal_level = logical`.** The older version also made logical
replication slots with `wal_level = replica`. Now this fails, as in PostgreSQL, with
SQLSTATE 55000: `logical decoding requires "wal_level" >= "logical"`. A server that has
such a slot does not start below `logical`:

```
logical replication slot "s" exists, but "wal_level" < "logical"
```

Set `wal_level = logical` in `postgresql.conf` **before** the first start with this version.
Existing slots then go on where they were. To go back to `replica`, first drop the slots
while the server runs with `logical`: `SELECT pg_drop_replication_slot('s');`

**Subscribers may lack changes.** Apply workers of the older version did not lock the rows
that they changed. If two workers, or a worker and a session on the subscriber, changed
the same rows at the same time, a change could be lost without an error. Compare each table
while nothing writes to it and the subscriber has caught up. Run this on both sides,
ordered by the primary key:

```sql
SELECT count(*), md5(string_agg(t::text, ',' ORDER BY id)) FROM t;
```

On the subscriber, run the `VACUUM` above first. If the results differ, copy the table
again. For a publication that lists its tables:

```sql
ALTER PUBLICATION pub DROP TABLE t;          -- publisher
ALTER SUBSCRIPTION s REFRESH PUBLICATION;    -- subscriber
TRUNCATE t;                                  -- subscriber
ALTER PUBLICATION pub ADD TABLE t;           -- publisher
ALTER SUBSCRIPTION s REFRESH PUBLICATION;    -- subscriber: copies t
```

`TRUNCATE` also removes rows that only the subscriber has. If `t` was published with a
column list or a `WHERE` clause, give it again with `ADD TABLE`. For a publication
`FOR ALL TABLES`, drop the subscription, truncate its tables and create it again.

**The workers have the settings of the subscription's owner.** `ALTER ROLE ... SET` for the
owner and `ALTER DATABASE ... SET` now apply to the table copy and to the apply workers, as
in PostgreSQL; for example a `lock_timeout` there now also ends a wait of a worker. Triggers
that a worker fires run with an empty `search_path`. This version still looks in `public`
then, PostgreSQL does not: write the schema of the tables that they use, or give the function
its own `SET search_path`.

**`wal_receiver_status_interval = 0`** now means what it does in PostgreSQL: a subscriber or
standby reports only when the other side asks. Before, 0 was 10 seconds.

**Subscribers no longer flush at each commit.** Apply workers now run with the subscription's
`synchronous_commit`, which is `off` unless you set it, as in PostgreSQL. Nothing is lost when
the subscriber crashes: it reports a commit to the publisher only after the flush, and the
publisher sends the rest again. But a publisher that names the subscription in
`synchronous_standby_names` waits for that flush, up to about `wal_writer_delay` (200 ms) for
each commit. If it does, set on the subscriber:

```sql
ALTER SUBSCRIPTION s SET (synchronous_commit = on);
```

## Directories that PostgreSQL uses too

**Views and tables that are refused now.** For a directory made by PostgreSQL,
goopg may now answer with SQLSTATE 0A000 for a view whose query it cannot read, or
for a table with dropped columns. The older version accepted them and
**read them wrongly**: such a view returned no rows, and in such a table values were
taken from the wrong column. Whatever was computed or copied from them
with the older version should be checked. Rows that it wrote into a table with
dropped columns may be damaged; look at them with PostgreSQL.

**Rows that PostgreSQL leaves out without an error.** Older versions did not note in the
catalog that a table has partitions or child tables. PostgreSQL then does not look for
them: a partitioned table is empty, and a table with `INHERITS` children has its own rows
only. goopg shows all rows. New tables are right. For the others, before PostgreSQL opens
the directory, stop the server, make a copy and run

```
goopg check-partitions -D <data-directory> --convert
```

It names each table it corrects (`noted for PostgreSQL that it has child tables`). To
see in PostgreSQL whether any is left (no row should come back):

```sql
SELECT DISTINCT inhparent::regclass FROM pg_inherits JOIN pg_class ON oid = inhparent WHERE NOT relhassubclass;
```

**Catalog rows that PostgreSQL does not find.** In each data directory that an older
version made, some indexes of the system catalogs do not lead to all rows: `pg_depend` in
every database, and with some hundred tables also `pg_constraint`, `pg_class` and others.
goopg reads the catalogs without these indexes. PostgreSQL uses them: it may, for example,
leave an index on a column that it drops. `goopg check-partitions -D <data-directory>
--convert` names the catalogs concerned (`built its indexes anew`) and repairs them. In
PostgreSQL, before anything else is changed, the same can be done for one database with

```
PGOPTIONS='-P' reindexdb --system -d <database>
```

**Primary keys and dependencies in PostgreSQL.** Older versions did not store a primary key
as a constraint, nor which columns, defaults, constraints, indexes and triggers belong to
a table. On such a directory PostgreSQL uses the primary key's index, but knows no
constraint of its name (`DROP CONSTRAINT`, `ON CONFLICT ON CONSTRAINT` and `GROUP BY` with
only the key fail), and `DROP TABLE` or `DROP COLUMN` leaves the indexes and the rest
behind, without an error. New tables are right. `goopg check-partitions
-D <data-directory> --convert` corrects the others before PostgreSQL opens the directory
(`noted its primary key as a constraint for PostgreSQL`, `noted for PostgreSQL what belongs
to it`). Whether a primary key was `DEFERRABLE` is not known any more: it is not. These
queries show in PostgreSQL what is left (no row should come back):

```sql
SELECT indrelid::regclass FROM pg_index WHERE indrelid >= 16384 AND indisprimary AND NOT EXISTS
(SELECT FROM pg_constraint WHERE conindid = indexrelid);
SELECT oid::regclass FROM pg_class c WHERE oid >= 16384 AND relkind IN ('r', 'p', 'f') AND NOT EXISTS (SELECT FROM pg_depend
WHERE classid = 'pg_class'::regclass AND objid = c.oid AND refclassid = 'pg_namespace'::regclass);
```

Functions, types, sequences and views have no such rows yet: drop these in goopg.

**Tables that PostgreSQL does not find.** This affects directories in which the older
goopg rolled back an `ALTER TABLE`, a `CREATE INDEX` or the like, and that PostgreSQL
opened afterwards. The older version marked the old catalog rows as deleted at once,
with a bit that PostgreSQL trusts. PostgreSQL then says
`relation "w1" does not exist` while goopg finds the table. goopg itself is not affected.

To see it, run this in both servers and compare; what only goopg lists is affected:

```sql
SELECT oid::regclass FROM pg_class WHERE oid >= 16384 AND relkind IN ('r', 'p', 'm', 'v') ORDER BY oid;
```

To repair it, stop PostgreSQL, open the directory with this version of goopg, and let it
write the catalog rows of each such table again:

```sql
ALTER TABLE w1 ADD COLUMN tmp int;
ALTER TABLE w1 DROP COLUMN tmp;
```

Do this before anything else is done with the directory in PostgreSQL: its VACUUM
removes the marked rows, and the table can then only come from a backup. `pg_dump` from
goopg and a restore in PostgreSQL avoids the problem altogether.

## Updates and rows that were lost under load

Older versions had two defects that gave no error. The results cannot be corrected
afterwards; compare with another source if the numbers matter:

- An `UPDATE` or `DELETE` that waited for another transaction's `UPDATE` of the same row
  could change nothing and report `UPDATE 0`, about once in 50000 updates of a row that
  25 clients change all the time. Counters and balances can be too low or too high.
- A query with a nested loop over a hash join over a filtered subquery could leave out
  up to 63 rows of the filter, and `SELECT ... FOR UPDATE` of this form did not lock them.
  Data copied with `INSERT ... SELECT` or `CREATE TABLE AS` can lack rows.

Five more gave wrong rows whenever a statement had a certain form:

- `WITH t AS (...)` in a statement that also uses a view over a table `t`: the view read
  the `WITH` query, not the table. An `UPDATE` or `DELETE` of the view changed the wrong
  rows of the table.
- A list of column aliases that uses the name of another column of the table, as in
  `FROM s AS x(b, a)` for the columns `a, b`: rows were missing if an index was used, and
  an `UPDATE` through a view of this form could change the wrong column.
- `INSERT INTO t AS x (b, a) ...`, with an alias and a list of columns: the list was
  ignored, and the values went into the first columns of the table in their order. With
  `ON CONFLICT` the wrong row could be updated, or a new one inserted.
- Two conditions `x IN (SELECT ...)`, `NOT IN`, `= ANY` or `op ALL` in one statement whose
  subqueries read the row of the outer query, in `SET`, `RETURNING`, `MERGE` or
  `ON CONFLICT DO UPDATE ... WHERE`: the second could get the answer of the first. `MERGE`
  could change or delete the wrong rows.
- A subquery that reads the `ctid` of the outer row read the `ctid` of its own row. The
  usual statement for removing duplicates, `DELETE FROM t WHERE NOT EXISTS (SELECT 1 FROM
  t z WHERE z.k = t.k AND z.ctid > t.ctid)`, deleted all rows, and the form with `EXISTS`
  and `<` none. `SET`, `RETURNING`, `MERGE` and the target list of `SELECT` were wrong too.

Look for such statements in applications and views, and check what they have written.

## Exclusion constraints

Older versions checked an `EXCLUDE` constraint for `INSERT` only. `UPDATE`, `COPY`, `MERGE`
and `INSERT ... ON CONFLICT` could store rows that conflict, and so could two sessions that
inserted at the same time. For a constraint `EXCLUDE USING gist (a WITH &&)` this finds
them:

```sql
SELECT x.ctid, y.ctid FROM t x JOIN t y ON x.a && y.a AND x.ctid < y.ctid;
```

If the constraint has a `WHERE` condition, add it for both rows.

## Roles that were renamed

After `ALTER ROLE ... RENAME`, older versions gave the tables of the role to the bootstrap
superuser at their next change or at a restart, and `GRANT` or `REVOKE` could drop the
entries of the role. What the files no longer have cannot be found again. If a role was
ever renamed, look for tables that `postgres` should not own, and give them back with
`ALTER TABLE ... OWNER TO`:

```sql
SELECT oid::regclass, relkind FROM pg_class WHERE relowner = 10 AND oid >= 16384;
```

Entries of privileges without a grantor, or with a number for a name, need `REVOKE ALL` and
a new `GRANT`:

```sql
SELECT oid::regclass, relacl FROM pg_class
  WHERE relacl::text ~ '/[,}]' OR relacl::text ~ '[{,/"][0-9]+[=,}"/]';
```

## Parameters stored for roles

In older versions an ordinary role could store parameters for itself that only a superuser
may set, for example `ALTER ROLE joe SET session_replication_role = 'replica'`, which skips
triggers and foreign keys. They stay stored. Look at all of them, and remove what does not
belong there with `ALTER ROLE ... RESET`:

```sql
SELECT setdatabase, setrole::regrole, setconfig FROM pg_db_role_setting;
```

## DDL waits for open transactions

`DROP TABLE`, `CREATE INDEX`, `TRUNCATE` and the like now take PostgreSQL's locks outside
a transaction block too, and wait until the transactions that use the table have ended.
Older versions did not wait, and rows of an open writer could be lost, or missing in the
new index. A statement that seems to hang waits for another session; this shows the
locks of the tables that somebody waits for:

```sql
SELECT l.pid, l.relation::regclass, l.mode, l.granted, a.state, a.query
FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
WHERE l.relation IN (SELECT relation FROM pg_locks WHERE NOT granted)
ORDER BY l.relation, l.granted DESC;
```

`SET lock_timeout = '5s'` limits the wait. `DETACH PARTITION` and `DROP TABLE` of a
partition also lock the partitioned table, so other sessions see them after the commit
only. An index that an older version built while rows were being written can lack some:
`REINDEX` it if in doubt.

## Types and schemas

**Schema of a type.** Older versions wrote enum, composite and range types to disk as
types of `public`, whatever their schema was, so that a restart moved them there. They
stay in `public` after the upgrade. `ALTER TYPE mood SET SCHEMA s1` moves one back.

**Base types** (`CREATE TYPE name (INPUT = ..., OUTPUT = ...)`) were not stored: after a
restart the type was gone and its columns were shown with the type `???`. The values are
still there, as text. This lists the columns:

```sql
SELECT a.attrelid::regclass, a.attname FROM pg_attribute a
WHERE a.attrelid >= 16384 AND a.attnum > 0 AND NOT a.attisdropped
  AND NOT EXISTS (SELECT FROM pg_type t WHERE t.oid = a.atttypid);
```

Give each a type that exists, in two steps, as goopg already takes the column for `text`:

```sql
ALTER TABLE tb ALTER COLUMN x TYPE varchar;
ALTER TABLE tb ALTER COLUMN x TYPE text;
```

goopg does not call the functions of a base type. It stores what was given as text,
and does not check it.

**Renamed types.** After `ALTER TYPE en RENAME TO en2` (or `ALTER DOMAIN`), older versions
went on with the old name for the columns that existed. The next `ALTER TABLE` stored
them as `text`, and `DROP TYPE en2` did not see that the table uses the type. If types
were renamed, look for such columns with `\d`, and set the type again:

```sql
ALTER TABLE te ALTER COLUMN x TYPE en2 USING x::text::en2;
```

**Domains after a rename.** After `ALTER SCHEMA s RENAME TO s2` (or `ALTER DOMAIN ... RENAME`,
`ALTER DOMAIN ... SET SCHEMA`), columns of a domain of that schema got NULL instead of the
domain's default, and the domain's CHECK and NOT NULL constraints did not apply until the next
restart. Rows written in that time may violate them. The elements of a domain over an array of
another domain (`CREATE DOMAIN da AS d[]`) were never checked, renamed or not. This lists
the columns of domains and of arrays of domains:

```sql
SELECT a.attrelid::regclass, a.attname, format_type(a.atttypid, a.atttypmod)
FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid LEFT JOIN pg_type e ON e.oid = t.typelem
WHERE a.attrelid >= 16384 AND a.attnum > 0 AND (t.typtype = 'd' OR e.typtype = 'd');
```

The first of these statements reports a violation in any column of the domain or of a domain over
it; the second finds the rows with a bad element in a column `a`, for `CHECK (VALUE > 0)`:

```sql
ALTER DOMAIN s2.d VALIDATE CONSTRAINT d_check;
SELECT * FROM w WHERE EXISTS (SELECT FROM unnest(a) e WHERE NOT e > 0);
```

VALIDATE CONSTRAINT is an error (`cannot alter type`) as long as a column with an array of the
domain exists; use a query like the second one then for every column. A row that violates
a constraint can only be changed by an UPDATE that corrects all of its columns.

**Domains over date, uuid, money, point and other types** became domains over `text` at a restart,
and reading a column of such a domain failed (`could not decode tuple`). The data directory
is not damaged: the columns can be read after the upgrade. A domain over `"char"` is the exception.
The catalog has `character` as its type, and the values of its columns stay unreadable. If you
have such a domain, copy these columns to `text` columns with the older version before
it is restarted.

**Domains over domains** now take over the default of the domain below, as in PostgreSQL. For
existing ones, set it with `ALTER DOMAIN dd SET DEFAULT 7`.

**Fields of composite types** whose type was written with a schema (`CREATE TYPE ct AS (m s.mood)`)
were stored as `text` if it was an enum or range type. Since the first restart the field takes any
text. Give the field its type again, and look for values that the type does not have:

```sql
ALTER TYPE ct ALTER ATTRIBUTE m TYPE mood;
SELECT * FROM u WHERE (c).m::text NOT IN ('x', 'y');
```

**DROP SCHEMA** without `CASCADE` is now refused if the schema contains anything, as in
PostgreSQL. Older versions dropped the schema and left its tables, views, functions and
types behind; after a restart they are in `public`. `ALTER TABLE t SET SCHEMA sf` moves
a table back once the schema exists again.

**Columns with the row type of a table** (`CREATE TABLE x (c t)`, where `t` is a table) are
`text` in the catalogs of the older version: `\d` shows `text`, and since the first restart
`(c).a` is an error. The values are complete. Give the columns their type again; for an array
use `t[]`:

```sql
ALTER TABLE x ALTER COLUMN c TYPE t USING c::t;
```

## DROP of what other objects use

Older versions dropped a table, a key, an index, a sequence or a view without looking at what
uses it. Now, as in PostgreSQL, DROP without CASCADE is an error (2BP01) that lists the
objects, and CASCADE drops them too. Scripts that drop tables in the wrong order need CASCADE
or another order.

- **Foreign keys without a table.** `DROP TABLE p` left the foreign keys that refer to `p`. They
  refused every new row until the next restart, which removes them; the log then has
  `referenced table missing, constraint dropped` with the name of the key. To see them before
  the upgrade, run this with the older version in each database:

  ```sql
  SELECT conrelid::regclass, conname FROM pg_constraint
  WHERE contype = 'f' AND confrelid NOT IN (SELECT oid FROM pg_class);
  ```

- **Views without a table** are still there and give an error when they are used
  (`relation "v1" does not exist`). Drop them or create the relation again.
- `ALTER TABLE t ALTER COLUMN c DROP DEFAULT` did nothing for a `serial` column. It works now.
  SET DEFAULT and DROP DEFAULT now change the partitions too, except with ONLY.
- A foreign key without a name over several columns gets the names of all of them, as in
  PostgreSQL: `t_a_b_fkey`, not `t_a_fkey`. Existing keys keep their names.

## Views, defaults and policies that depend on search_path

A view, a column default, a constraint, an index expression, a policy or a trigger
condition now keeps the tables, sequences and functions it was created with. Renaming them
or their schema, or another `search_path`, changes nothing. Older versions looked the names
up at each use, with the `search_path` of the user: whoever can create objects in a schema
in front of the right one could make a view or policy use them. Objects made by an older
version keep that behaviour until they are created again. The server does not do that
itself, for it cannot know which `search_path` was meant. It lists them in its log at every
start:

```
WARN objects made by an older version find relations and functions by the search_path of their reader ... database=5 count=2 objects="view v1; policy p on table d"
```

`database` is the OID in `pg_database`. To repair a database, connect to it as a superuser,
set the `search_path` under which the objects were created, look at the definitions and
create them again. In psql:

```sql
SET search_path = public;

SELECT format('CREATE OR REPLACE VIEW %s AS %s', oid::regclass, pg_get_viewdef(oid))
FROM pg_class WHERE relkind = 'v' AND oid >= 16384 ORDER BY oid \gexec

SELECT format('ALTER TABLE %s ALTER COLUMN %I SET DEFAULT %s',
              adrelid::regclass, attname, pg_get_expr(adbin, adrelid))
FROM pg_attrdef JOIN pg_attribute ON attrelid = adrelid AND attnum = adnum
WHERE adrelid >= 16384 AND attgenerated = '' \gexec

-- Policies: drop each of these and create it again with its names qualified.
SELECT polname, polrelid::regclass, pg_get_expr(polqual, polrelid), pg_get_expr(polwithcheck, polrelid)
FROM pg_policy;
```

CHECK constraints, generated columns, indexes, triggers, materialized views and functions
with default arguments have to be dropped and created again; or dump the database with
`pg_dump` and restore it. Restart the server afterwards: the warning is gone when nothing is
left. A view with `SELECT *` also has fixed columns now, as in PostgreSQL, and does not
get those that its table gets later.

An older version cannot use a directory in which this version has created such objects.

## Functions outside of search_path

Up to now a function could be called by its name alone when its schema was not in
`search_path`. PostgreSQL does not find it, and neither does this version:

```
ERROR:  function g(integer) does not exist
```

Write the schema in the call, or set `search_path`, for the role, the database or in the
function that makes the call (`ALTER FUNCTION ... SET search_path = ...`). Views, defaults and
the other stored expressions keep working.

These are the functions that are in neither `public` nor `pg_catalog`; look for calls of them
in the application and in function bodies:

```sql
SELECT oid::regprocedure FROM pg_proc
WHERE oid >= 16384 AND pronamespace NOT IN ('public'::regnamespace, 'pg_catalog'::regnamespace);
```

## Statements that changed the object of another role

`ALTER`, `DROP`, `COMMENT`, `GRANT`, `REVOKE` and `CREATE OR REPLACE` for functions, procedures
and aggregates now find an object without a schema in its name through `search_path`, as in
PostgreSQL, and look for it once:

```
ERROR:  function g(integer) does not exist
```

Older versions looked in all schemas, once for the owner check and again for the change. If
several schemas had a function of the name, a user could change, take over or drop one of
somebody else. The same was possible with `ALTER ROUTINE` for a schema that has a function and a
procedure of one name, and with `ALTER COLLATION` and `ALTER CONVERSION` for an object in
`public`. Every user who could own such an object could do this, so look at the objects that
have the name of another one. For functions:

```sql
SELECT p.oid::regprocedure, p.proowner::regrole AS owner, n.nspowner::regrole AS schema_owner,
       p.prosecdef, p.proconfig, p.proacl
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE p.oid >= 16384 AND EXISTS (SELECT 1 FROM pg_proc q
  WHERE q.oid >= 16384 AND q.oid <> p.oid AND q.proname = p.proname
    AND (q.pronamespace = p.pronamespace OR q.proargtypes = p.proargtypes))
ORDER BY p.proname, 1;
```

An owner, `SECURITY DEFINER`, a setting or a privilege that nobody meant shows such a change.
Then the collations and conversions:

```sql
SELECT 'collation' AS kind, collnamespace::regnamespace AS schema, collname AS name, collowner::regrole AS owner
FROM pg_collation WHERE oid >= 16384
UNION ALL SELECT 'conversion', connamespace::regnamespace, conname, conowner::regrole
FROM pg_conversion WHERE oid >= 16384 ORDER BY 1, 3, 2;
```

Repair them with `ALTER ... OWNER TO`, and create a function again whose body you do not know.
`ALTER FUNCTION f ...` without an argument list changed all functions of the name; it is now an
error if there are several.

## Large values that were mixed up

Values of more than about 2000 bytes are stored outside of the row, under a number. After a
restart, older versions gave these numbers again in every database other than `postgres`, and after
the promotion of a running standby in all databases. A new large value then got the number of an
old one of the same table. A query returns the old value for the new row, mostly without an error;
sometimes it fails with `pglz: ...` or `missing chunk number`. The old row reads right. If the
database `postgres` had more large values than the others, nothing happened.

This version does not give a number twice, but it cannot know which rows are damaged. No SQL query
finds them. Both values are still on disk, and a script gets them back:

1. Do not write to the tables before this is done, and run no `VACUUM`, `VACUUM FULL`, `CLUSTER`
   or `ALTER TABLE` on them. goopg does not remove old large values so far. A version that does can
   remove what the script needs, so run it before such an upgrade.
2. Stop the server and copy the data directory.
3. Run `scripts/toast-mixed-values.py COPY --out VALUES`. It needs Python 3 and only reads the
   copy. For each damaged value it prints the database, the file number and the ctid of the row, and
   writes the right value to a file in `VALUES`. "one of 2 values" means that it cannot tell which
   one belongs to the row; there is a file for each. "deleted or updated" is an old version of a
   row, and needs nothing.

In the database with that OID, find the table and the keys of the rows. The ctid is right as long
as nobody has written to the table:

```sql
SELECT oid, datname FROM pg_database;
SELECT oid::regclass FROM pg_class WHERE relfilenode = 16386;
SELECT ctid, id FROM t WHERE ctid IN ('(0,4)', '(0,5)');
```

If the rows can be read, store the values again, here in psql for a column `v` of type `text`. For
`bytea`, leave out `convert_from`:

```
\set v `base64 -w0 VALUES/16385.16386.0.4.1`
UPDATE t SET v = convert_from(decode(:'v', 'base64'), 'UTF8') WHERE id = 4;
```

A row whose value gives an error can be neither updated nor deleted. Copy the table without that
value, and use the keys in the conditions, not the ctid:

```
CREATE TABLE t_new (LIKE t INCLUDING ALL);
INSERT INTO t_new SELECT * FROM t WHERE id NOT IN (4, 5);
\copy (SELECT id, other FROM t WHERE id IN (4, 5)) TO 'rest'
\copy t_new (id, other) FROM 'rest'
```

Then store the values in `t_new` as above, drop `t` and rename `t_new`. Foreign keys, triggers,
privileges and views have to be made again. The script reports the rows of the first way again as
"deleted or updated".

A standby or a backup with `pg_basebackup` has the same damage as its primary. A dump with
`pg_dump` contains the wrong values and nothing to repair them with.
