-- Outputs of subqueries below outer joins that are computed there.
create table ojh_a (id int primary key, v int, w text); insert into ojh_a select i, i % 10, i from generate_series(1, 1000) i;
create table ojh_b (id int primary key, v int, w text); insert into ojh_b select i, i % 10, i from generate_series(1, 1000) i; vacuum analyze ojh_a, ojh_b;
create extension postgres_fdw;
do $$ begin execute format('create server lo foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for current_user server lo options (user 'postgres', password_required 'false');
create foreign table ojh_fa (id int, v int, w text) server lo options (table_name 'ojh_a'); create foreign table ojh_fb (id int, v int, w text) server lo options (table_name 'ojh_b');
create table ojh_c as select * from ojh_a a where id < 50; vacuum analyze ojh_c; create foreign table ojh_fc (id int, v int, w text) server lo options (table_name 'ojh_c');
explain (verbose, costs off) select q.a, b.id from (select 13 from ojh_fa where id = 13) q(a) right join ojh_fb b on (q.a = b.id) where b.id between 10 and 15;
explain (verbose, costs off) select q.*, c.id from ojh_c c left join (select 13, a.id, b.v from ojh_fa a join ojh_fb b on a.id = b.id where a.id = 12) q(a, b, c) on (c.id = q.b);
explain (verbose, costs off) select q.a + 1, coalesce(q.b, 'n') , c.id from ojh_fc c left join (select 13, w || 'x', id from ojh_fa) q(a, b, c) on (c.id = q.c);
explain (verbose, costs off) select c.id, q.* from ojh_fc c left join (select 13, a.id, b.id from ojh_fa a right join ojh_fb b on (a.id = b.id) where a.id = 12) q(a, b, c) on (c.id = q.b) where c.id between 10 and 15;
explain (verbose, costs off) select q.*, b.id from ojh_fb b left join (select 13, id, v from ojh_fa where v = 3) q(a, b, c) on (q.b = b.id) order by q.a, b.id;
explain (verbose, costs off) select q.*, b.id from ojh_fb b left join (select 13, id + 1, v from ojh_fa where v = 3) q(a, b, c) on (q.b = b.id);
explain (verbose, costs off) select q.a, count(*) from ojh_c b left join (select 13, id, v from ojh_fa where v = 3) q(a, b, c) on (q.b = b.id) group by q.a;
explain (verbose, costs off) select c.id, q.one, r.two from ojh_c c left join (select 1 one, id from ojh_fa) q on c.id = q.id left join (select 2 two, id from ojh_fb) r on q.one = r.id;
select c.id, q.one, r.two from ojh_c c left join (select 1 one, id from ojh_fa where id % 2 = 0) q on c.id = q.id left join (select 2 two, id from ojh_fb) r on q.one = r.id where c.id < 5 order by 1;
