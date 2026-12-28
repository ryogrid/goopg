# Using `postgres_fdw` in goopg

`postgres_fdw` lets a table in goopg stand for a table on another PostgreSQL
18 server, or on another goopg server. goopg contains a Go port of the
extension of PostgreSQL 18.3. SQL, options, functions and messages are those of
the original, so the
[PostgreSQL manual](https://www.postgresql.org/docs/18/postgres-fdw.html)
applies. This page shows how to start, sums up the options, and lists what is
different in goopg.

How it works inside is described in
[the design documents](../design/postgres-fdw/README.md).

## Before you start

- Nothing has to be installed, preloaded or configured. The extension is part of
  the server. `shared_preload_libraries = 'postgres_fdw'` is allowed and not needed.
- The remote server must accept connections from the goopg server
  (`listen_addresses`, `pg_hba.conf`).

## Quick start

On the remote server there are two tables, `sales.customer` and `sales.orders`,
and a role `app` that may use them. On goopg:

```sql
CREATE EXTENSION postgres_fdw;

CREATE SERVER sales_db FOREIGN DATA WRAPPER postgres_fdw
    OPTIONS (host 'db.example.com', port '5432', dbname 'shop');

CREATE USER MAPPING FOR CURRENT_USER SERVER sales_db
    OPTIONS (user 'app', password 'app-secret');

CREATE SCHEMA sales;
IMPORT FOREIGN SCHEMA sales LIMIT TO (customer, orders)
    FROM SERVER sales_db INTO sales;

SELECT * FROM sales.customer WHERE id = 7;
```

Instead of `IMPORT FOREIGN SCHEMA` a table can be declared by hand, also with a
different name and only some of the columns:

```sql
CREATE FOREIGN TABLE big_orders (id int, amount numeric(10,2))
    SERVER sales_db OPTIONS (schema_name 'sales', table_name 'orders');
```

Reading and writing look the same as for a local table:

```sql
BEGIN;
INSERT INTO sales.customer VALUES (101, 'new customer') RETURNING id;
UPDATE sales.orders SET amount = amount + 1 WHERE customer_id = 7;
DELETE FROM sales.orders WHERE id > 4990;
COMMIT;
```

`SELECT ... FOR UPDATE`, `COPY ... FROM`, `TRUNCATE`, `ANALYZE` and
`INSERT ... ON CONFLICT DO NOTHING` work too. A foreign table can be a partition
of a local partitioned table:

```sql
CREATE TABLE ev (id int, region text) PARTITION BY LIST (region);
CREATE TABLE ev_local PARTITION OF ev FOR VALUES IN ('here');
CREATE FOREIGN TABLE ev_remote PARTITION OF ev FOR VALUES IN ('there')
    SERVER sales_db OPTIONS (table_name 'ev_remote');
```

[Sharding with `postgres_fdw`](postgres-fdw-sharding.md) explains how to divide a table over
several servers this way.

To remove everything: `DROP EXTENSION postgres_fdw CASCADE`. This drops servers,
user mappings and foreign tables on goopg. The remote tables are not touched.

## See what is sent

`EXPLAIN VERBOSE` prints the statement for the remote server:

```sql
EXPLAIN (VERBOSE, COSTS OFF)
SELECT * FROM sales.orders WHERE placed > now() - interval '1 day' AND amount > 10;
```

```text
 Foreign Scan on sales.orders
   Output: id, customer_id, amount, placed
   Filter: (orders.placed > (now() - '1 day'::interval))
   Remote SQL: SELECT id, customer_id, amount, placed FROM sales.orders WHERE ((amount > 10::numeric))
```

A condition is sent only if it certainly means the same on both servers. The
others appear as `Filter` and are applied by goopg; here it is the one with
`now()`. Joins, aggregates, `ORDER BY` and `LIMIT` are also sent when that is
possible and looks cheaper.

### When a query is slow

1. Look for a `Foreign Scan` that fetches far more rows than are needed.
2. Give the planner statistics: run `ANALYZE` on the foreign tables, or set
   `use_remote_estimate`. The first is cheap for later queries but gets old, the
   second asks the remote server each time a query is planned.
3. Raise `fetch_size` for large results and `batch_size` for large inserts.

In the example above, the join and the sum over both tables were computed by
goopg even after `ANALYZE`. With

```sql
ALTER SERVER sales_db OPTIONS (ADD use_remote_estimate 'true');
```

the whole query became one remote statement:

```text
 Foreign Scan
   Output: c.name, (sum(o.amount))
   Relations: Aggregate on ((sales.customer c) INNER JOIN (sales.orders o))
   Remote SQL: SELECT r1.name, sum(r2.amount) FROM (sales.customer r1 INNER JOIN sales.orders r2 ON (((r1.id = r2.customer_id)))) GROUP BY 1 ORDER BY sum(r2.amount) DESC NULLS FIRST LIMIT 3::bigint
```

Autovacuum does not analyse foreign tables, so repeat `ANALYZE` when the remote
data has changed much.

## Options

Add, change and remove options with `OPTIONS (ADD name 'value')`,
`(SET name 'value')` and `(DROP name)` in `ALTER SERVER`, `ALTER USER MAPPING` and
`ALTER FOREIGN TABLE`. All values are quoted, also numbers. An option of a table
overrides the same option of its server.

**Connection.** The server takes the connection parameters of libpq, such as
`host`, `port`, `dbname`, `connect_timeout`, `sslmode`, `sslrootcert`, `options`
and `target_session_attrs`. `user`, `password` and `sslpassword` belong to the
user mapping. `sslcert` and `sslkey` are allowed in both, in a mapping only for superusers.

| Option | Where | Default | Meaning |
|---|---|---|---|
| `schema_name`, `table_name` | table | the local names | name of the remote table |
| `column_name` | column | the local name | name of the remote column |
| `use_remote_estimate` | server, table | `false` | ask the remote server for row counts and costs |
| `fdw_startup_cost`, `fdw_tuple_cost` | server | `100`, `0.2` | cost added per scan and per row |
| `fetch_size` | server, table | `100` | rows per fetch |
| `batch_size` | server, table | `1` | rows per remote `INSERT` |
| `extensions` | server | none | extensions, installed on both sides, whose functions and operators may be sent |
| `async_capable` | server, table | `false` | read several foreign tables under one `Append` at the same time, see below |
| `updatable` | server, table | `true` | allow `INSERT`, `UPDATE`, `DELETE` |
| `truncatable` | server, table | `true` | allow `TRUNCATE` |
| `analyze_sampling` | server, table | `auto` | how `ANALYZE` samples: `off`, `auto`, `random`, `system`, `bernoulli` |
| `keep_connections` | server | `on` | keep the connection for the next statement |
| `parallel_commit`, `parallel_abort` | server | `false` | end the transactions of several servers at the same time |
| `password_required` | mapping | `true` | see [Passwords and privileges](#passwords-and-privileges) |
| `use_scram_passthrough` | server, mapping | `false` | log in with the SCRAM keys of the client instead of a stored password |

`async_capable` helps when a query reads partitions, or parts of a `UNION ALL`, that are on
different servers: goopg then waits for all of them together. `EXPLAIN` shows `Async Foreign
Scan`. Tables with the same server and user mapping share a connection and are still read in turn.
For such scans goopg sends the first `FETCH` right behind `DECLARE CURSOR`, and does not wait for the answer to `CLOSE`, as
PostgreSQL does; so on a network each table costs one round trip before its query starts (for `START TRANSACTION`) and not two.
Set `parallel_commit` too, else the commits are done one after the other. `bench/sharding/demo_q18.sh` shows a partitioned table
over two machines.

`IMPORT FOREIGN SCHEMA ... OPTIONS (...)` knows `import_collate`,
`import_generated` and `import_not_null` (all `true`), and `import_default`
(`false`).

The setting `postgres_fdw.application_name` sets the name the remote server sees
for the session. It can stand in `postgresql.conf` or be changed with `SET`, and
understands the escapes `%a %u %d %C %c %p`.

## Transactions

- The first use of a server in a transaction opens a remote transaction. It ends
  together with the local one, and savepoints are repeated on the remote side.
- The remote transaction runs at `REPEATABLE READ`, or at `SERIALIZABLE` if the local
  one does. All statements of one local transaction therefore see the same
  remote data. A concurrent change of the same remote row can cause error 40001;
  repeat the transaction then.
- Commit is not atomic over several servers. If one fails at the last moment, another
  may already have committed. `PREPARE TRANSACTION` is refused after a foreign
  table has been used.

## Connections

A session opens one connection per server and user mapping and keeps it until it ends.

```sql
SELECT server_name, valid FROM postgres_fdw_get_connections();
SELECT postgres_fdw_disconnect('sales_db');
SELECT postgres_fdw_disconnect_all();
```

A connection in use by the current transaction is not closed by these functions.
After `ALTER SERVER` or `ALTER USER MAPPING` a new connection is made when it is next possible.

## Passwords and privileges

- Creating the extension needs a superuser. Others need `GRANT USAGE ON FOREIGN
  DATA WRAPPER` to create a server, and `GRANT USAGE ON FOREIGN SERVER` to create
  foreign tables and their own user mapping.
- For users who are not superusers the mapping must hold a password and the remote
  server must ask for it. Otherwise they could use the identity of the goopg server
  process. A superuser can lift this with `password_required 'false'` in a mapping;
  do that only for a remote login you would give to that user anyway.
- Passwords are stored as plain text in the catalog, as in PostgreSQL. They are visible to
  superusers, to the mapped user if they own the server or have `USAGE` on it, and in
  dumps made by a superuser. `use_scram_passthrough` avoids storing one: the
  remote role must then have the same SCRAM secret as the local role.

## Common errors

| Message | What to do |
|---|---|
| `could not connect to server "..."` | DETAIL has the reason: address, port, `pg_hba.conf`, password |
| `user mapping not found for user "..."` | `CREATE USER MAPPING` for this role, or for `PUBLIC` |
| `password or GSSAPI delegated credentials required` | the mapping of a user who is not a superuser has no password |
| `relation "..." does not exist` with `CONTEXT: remote SQL command` | the remote table is missing: set `schema_name` and `table_name` |
| `invalid option "..."` | HINT names a similar option; check also whether it belongs to the server, the mapping or the table |
| `foreign table "..." does not allow deletes` | `updatable` is `false` |
| `cannot PREPARE a transaction that has operated on postgres_fdw foreign tables` | use an ordinary `COMMIT` |

The text after `remote SQL command:` is the statement that failed on the remote server.

## Differences from PostgreSQL

Results are the same as far as is known; most differences are about speed.

- **More is computed by goopg.** `UPDATE ... FROM` and `DELETE ... USING` are not sent
  as a whole if they contain an outer join, a subquery or a view. Some constant
  expressions keep a condition local.
- **`EXPLAIN VERBOSE`** can list more columns under `Output:` than PostgreSQL does. The
  `Remote SQL` asks only for the needed ones.
- **Concurrent updates.** When `SELECT ... FOR UPDATE` finds that another session has changed a row
  first, goopg computes the query again for the new row, as PostgreSQL does. `UPDATE ... FROM`,
  `DELETE ... USING` and queries on partitioned tables use a simpler check, which can miss that a
  join condition no longer holds. With `EXISTS (...)`, goopg can return a row that PostgreSQL drops.
- **`WITH` that changes data** runs to its end before the main statement starts.
- **Text search** functions such as `to_tsvector` do not exist in goopg, and rows cannot be sorted by
  a user-defined operator class.
- **Connections.** GSSAPI and OAuth logins are refused. Certificates with SHA-1
  signatures are rejected.

As in PostgreSQL, a foreign table cannot have indexes, primary keys, unique or foreign
keys, and cannot be used with `MERGE` as the target or with `COPY ... TO`. `VACUUM` skips it
with a warning.
`ON CONFLICT DO UPDATE` is not supported either.

## Text and collations with mixed servers

goopg orders and compares text by its bytes, as the collation `C` does, whatever the locale of the database is.
A PostgreSQL server whose database has another collation, for example `en_US.UTF-8`, orders text
differently. If goopg and PostgreSQL servers are used together, conditions such as `t < 'a'` and `ORDER BY t`
that are sent to the remote server follow its collation: rows can be missing, and an ordered read of
several partitions (Merge Append) or a merge join can return wrong results. There is no error or warning.
The original `postgres_fdw`, too, needs the same collation on both sides.

Do one of these:

- create the databases of all servers with the collation `C` (`initdb --locale=C`, or
  `CREATE DATABASE ... TEMPLATE template0 LOCALE 'C'`), or
- declare the text columns with `COLLATE "C"`, both in the table of the remote server and in the foreign table
  (and in the partitioned table above it).

## goopg as the remote server

The original `postgres_fdw` of PostgreSQL 18 can use goopg as its remote server. The
quick start works unchanged on PostgreSQL, with the address of goopg in
`CREATE SERVER`. A test compares scans, joins, writes, `COPY`, cursors, savepoints,
errors and `IMPORT FOREIGN SCHEMA` with PostgreSQL as the remote server.
