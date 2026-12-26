-- Subqueries with outputs that are computed, joined by the clauses of a query with
-- a locking clause.
create table lsq_a (id int primary key, v int, w text); insert into lsq_a select i, i % 10, i from generate_series(1, 1000) i;
create table lsq_b (id int primary key, v int, w text); insert into lsq_b select i, i % 10, i from generate_series(1, 1000) i;
create table lsq_c as select * from lsq_a where id < 50; vacuum analyze lsq_a, lsq_b, lsq_c;
create extension postgres_fdw;
do $$ begin execute format('create server lo foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server lo options (user 'postgres', password_required 'false');
create foreign table lsq_fa (id int, v int, w text) server lo options (table_name 'lsq_a'); create foreign table lsq_fb (id int, v int, w text) server lo options (table_name 'lsq_b');
create foreign table lsq_fc (id int, v int, w text) server lo options (table_name 'lsq_c');
explain (verbose, costs off) select * from lsq_c c left join (select 13, a.id from lsq_fa a) ss on c.id = ss.id for update of c;
explain (verbose, costs off) select * from lsq_c c left join (select a.*, coalesce(a.w || b.w, 'foobar') from lsq_fa a join lsq_fb b on a.id = b.id and a.id < 100) ss on c.id = ss.id for update of c;
explain (verbose, costs off) select * from lsq_fc c left join (select a.*, coalesce(a.w || b.w, 'foobar') from lsq_fa a join lsq_fb b on a.id = b.id and a.id < 100) ss on c.id = ss.id order by c.id for update of c;
-- the lock reaches the tables of the subquery, which an outer join must not extend
explain (verbose, costs off) select * from lsq_c c left join (select 13, a.id from lsq_a a) ss on c.id = ss.id for update;
explain (verbose, costs off) select * from lsq_c c left join (select 13, a.id from lsq_a a) ss on c.id = ss.id for update of ss;
explain (verbose, costs off) select * from lsq_c c join (select 13 x, a.id from lsq_a a left join lsq_b b on a.id = b.id) ss on c.id = ss.id for update of ss;
explain (costs off) select * from lsq_c c left join (select 13 x, a.id from lsq_a a) ss on c.id = ss.id where ss.id < 20 for update;
create view lsq_v as select a.id, b.w, 5 five from lsq_a a join lsq_b b on a.id = b.id;
explain (verbose, costs off) select * from lsq_c c left join lsq_v on c.id = lsq_v.id for update of lsq_v;
with q as (select id, 3 z from lsq_a) select * from lsq_c c left join q on c.id = q.id where c.id < 3 order by c.id for update;
select c.id, ss.k, ss.id from lsq_c c left join (select 13 k, a.id from lsq_a a where a.id % 2 = 0) ss on c.id = ss.id where c.id < 4 order by 1 for update of c;
select c.id, ss.k, ss.id from lsq_c c left join (select 13 k, a.id from lsq_fa a where a.id % 2 = 0) ss on c.id = ss.id where c.id < 4 order by 1 for update of c;
select c.id, ss.k, ss.id from (select 13 k, a.id from lsq_fa a where a.id % 2 = 0) ss right join lsq_fc c on c.id = ss.id where c.id < 4 order by 1 for share of c nowait;
