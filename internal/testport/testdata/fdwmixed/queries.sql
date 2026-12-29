-- Rows that must not depend on where the partitions are.
\set ON_ERROR_STOP off
\set q1 'select grp, count(*), sum(val), min(name), max(note), avg(val), count(note) from acc group by grp order by grp'
\set q2 'select a.grp, count(*), sum(i.qty * i.price) from acc a join item i using (id) where i.day < date ''2024-06-01'' group by a.grp having count(*) > 60 order by 3 desc, 1 limit 7'
\set q3 'select a.id, a.name, i.line, i.price from acc a left join item i on i.id = a.id and i.qty > 45 order by a.id desc, i.line limit 12'
\set q4 'select l.label, count(*), max(a.f) from loc l join acc a on a.grp = l.id group by l.label order by l.label collate "C"'
\set q5 'select id, val, rank() over (partition by grp order by val desc, id) from acc where grp in (3, 5) order by grp, 3, id limit 20 offset 5'
\set q6 'select count(distinct grp), count(distinct note), sum(f)::numeric(20,6), stddev(val)::numeric(20,6), string_agg(name, '','' order by id) filter (where id < 6) from acc'
\set q7 'select id from acc where exists (select from item i where i.id = acc.id and i.price > 990) and not exists (select from item i where i.id = acc.id and i.qty = 3) order by id'
\set q8 'select id, (select sum(qty) from item i where i.id = a.id), (select max(k) from mv where k < a.id) from acc a where id % 97 = 1 order by id'
\set q9 'select id from acc where name like ''name 1%'' union select id from item where price < 5 except select id from acc where grp = 4 order by 1 limit 15'
\set q10 'with t as (select grp, sum(val) s from acc group by grp) select * from t where s > (select avg(s) from t) order by s desc'
\set q11 'select grp, note, grouping(note), sum(val) from acc where grp < 2 and id < 200 group by rollup (grp, note) order by 1, 3, note collate "C" nulls first'
\set q12 'select * from acc where id = any(array[5, 6, 7, 8, null]) or name = ''name 9'' order by id'
\set q13 'select a.id, b.id from acc a full join (select * from acc where id > 995) b on a.id = b.id + 2 where a.id > 990 or a.id is null order by 1, 2'
\set q14 'select date_trunc(''month'', day)::date m, count(*), min(price), max(price) from item group by 1 order by 1'
\set q15 'select id, x from acc, lateral (select sum(price) x from item where item.id = acc.id) l where acc.id between 100 and 110 order by 1'
\set q16 'select distinct grp, note is null from acc order by 1 desc, 2 limit 9'
\set q17 'select id, val from acc order by val desc nulls last, id limit 10'
\set q18 'select tableoid::regclass::text, count(*), bool_and(ctid is not null) from acc group by 1 order by 1'
\echo partitionwise off
:q1; :q2; :q3; :q4; :q5; :q6; :q7; :q8; :q9; :q10; :q11; :q12; :q13; :q14; :q15; :q16; :q17; :q18;
set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on;
\echo partitionwise on
:q1; :q2; :q3; :q4; :q5; :q6; :q7; :q8; :q9; :q10; :q11; :q12; :q13; :q14; :q15; :q16; :q17; :q18;
\if :one
\else
\o /dev/null
alter server s1 options (add async_capable 'true', add use_remote_estimate 'true', add fetch_size '7'); alter server s2 options (add async_capable 'true', add use_remote_estimate 'true', add fetch_size '7');
\o
\endif
\echo async, estimates of the shards, small fetches
:q1; :q2; :q3; :q4; :q5; :q6; :q7; :q8; :q9; :q10; :q11; :q12; :q13; :q14; :q15; :q16; :q17; :q18;
\echo prepared
prepare p (int, text) as select a.id, a.name, i.price from acc a join item i using (id) where a.id > $1 and a.name < $2 order by 1, 3 limit 3;
execute p (10, 'name 5'); execute p (900, 'name 7'); set plan_cache_mode = force_generic_plan; execute p (10, 'name 5'); execute p (900, 'name 7');
\echo cursor
begin; declare c scroll cursor for select id, val from acc where grp = 1 order by id; fetch 3 from c; fetch backward 2 from c; move 20 in c; fetch 2 from c; close c; commit;
-- Text order: each shard sorts its part.
select c, id from tx order by c, id; select u, id from tx order by u collate "C" desc, id; select u, id from tx order by u, id;
select min(c), max(c), min(u), max(u), count(distinct u) from tx; select id from tx where u < 'b' order by id; select id from tx where c between 'A' and 'a' order by id;
select a.id, b.id from tx a join tx b on a.c = b.c and a.id < b.id order by 1, 2; select upper(u), lower(u), length(u), initcap(u) from tx order by id;
select u from tx where u ilike 'A%' order by id; select id from tx where u ~ '^[[:alpha:]]' order by id;
