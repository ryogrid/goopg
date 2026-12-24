-- Subqueries and views in FROM are pulled up in a statement with a locking clause too.
\set VERBOSITY terse
set client_min_messages = warning;
create table a (i int primary key, x text);
create table b (i int primary key, x text);
create table c (i int, x text);
insert into a select i, 'a' || i from generate_series(1, 2000) i;
insert into b select i, 'b' || i from generate_series(1, 1500) i;
insert into c select i, 'c' || i from generate_series(1, 1000) i;
create view va as select i, x from a where i < 100;
analyze a, b, c;
set max_parallel_workers_per_gather = 0;
\set q 'explain (verbose, costs off)'
:q select * from (select i from a where i = 50) s for update;
:q select * from (select i from a where i = 50) s, b where s.i = b.i for update of s;
:q select * from (select i from a where i = 50) s, b where s.i = b.i for update of b;
-- The names inside of the subquery are not those of the clause.
:q select * from (select i from a where i < 50) b1, b where b1.i = b.i for update of b for share of b1;
:q select * from (select i from a where i < 50) a, b where a.i = b.i for update of b;
:q select * from (select a.i, c.x from a, c where a.i = c.i) s join b on s.i = b.i for no key update skip locked;
:q select * from va, b where va.i = b.i for update;
:q select * from va v, b where v.i = b.i for update of v;
-- WITH queries are not locked, neither are the tables in them.
:q with w as (select * from a) select * from w, b where w.i = b.i for update;
:q select * from (select * from (select i from b) t) s, a where s.i = a.i for update of s;
-- outer joins
:q select * from a left join (select i from b) s on a.i = s.i for update;
:q select * from (select a.i, b.i j from a left join b on a.i = b.i) z for update of z;
-- The row of a UNION ALL is computed by its members.
create table e (i int);
analyze e;
:q select * from (select i, x from b union all select i + 1, 'c' from c) s, a where s.i = a.i for update of a;
:q select * from c, (select i from e union all select i from b) s where s.i = c.i;
-- not pulled up
:q select * from (select i, count(*) from b group by i) s, a where s.i = a.i for update of s;
-- rows
begin;
select * from (select i, x from a where i < 4) s, b where s.i = b.i for update of s;
select i, xmax::text <> '0' as locked from a where i < 6 order by i;
select count(*) from b where xmax::text <> '0';
update a set x = s.x from (select i, x from b where i < 3) s where s.i = a.i returning *;
delete from a using (select b.i from b, c where b.i = c.i) s where s.i = a.i and a.i > 997 returning *;
rollback;
drop view va;
drop table a, b, c, e;
