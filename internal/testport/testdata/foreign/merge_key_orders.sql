-- Remote orders for the merge clauses of outer joins, also of keys with one value.
create table mko_a (id int primary key, v int, w text); insert into mko_a select i, i % 10, i from generate_series(1, 1000) i;
create table mko_b (id int primary key, v int, w text); insert into mko_b select i, i % 10, i from generate_series(1, 1000) i; vacuum analyze mko_a, mko_b;
create extension postgres_fdw;
do $$ begin execute format('create server lo foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server lo options (user 'postgres', password_required 'false');
create foreign table mko_fa (id int, v int, w text) server lo options (table_name 'mko_a'); create foreign table mko_fb (id int, v int, w text) server lo options (table_name 'mko_b');
create table mko_c as select * from mko_a a where id < 50; vacuum analyze mko_c; create foreign table mko_fc (id int, v int, w text) server lo options (table_name 'mko_c');
alter server lo options (add use_remote_estimate 'true');
explain (verbose, costs off) select c.id, q.* from mko_fc c left join (select 13, a.id, b.id from mko_fa a right join mko_fb b on (a.id = b.id) where a.id = 12) q(a, b, c) on (c.id = q.b) where c.id between 10 and 15;
explain (verbose, costs off) select * from mko_fc c left join mko_fa a on c.id = a.v and a.v = 3;
explain (verbose, costs off) select * from mko_c c left join (mko_fa a join mko_fb b on a.id = b.id) on c.id = a.v and a.v = 3;
explain (verbose, costs off) select * from mko_c c left join (mko_fa a join mko_fb b on a.id = b.id and a.v = 3) on c.id = a.v;
explain (verbose, costs off) select * from mko_c c left join (select * from mko_fa where v = 3) a on c.id = a.v;
explain (verbose, costs off) select * from mko_c c join (mko_fa a join mko_fb b on a.id = b.id and a.v = 3) on c.id = a.v;
explain (verbose, costs off) select * from mko_c c full join (select * from mko_fa where id = 3) a on c.id = a.id;
