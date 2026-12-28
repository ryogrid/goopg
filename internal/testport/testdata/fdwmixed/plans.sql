-- What the shards receive. Only the two coordinators have such plans.
\set ON_ERROR_STOP off
\set x 'explain (verbose, costs off)'
:x select grp, count(*), sum(val) from acc group by grp;
:x select a.grp, sum(i.qty) from acc a join item i using (id) group by a.grp order by 1 limit 3;
set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on;
:x select grp, count(*), sum(val) from acc group by grp order by grp;
:x select id, count(*), sum(price) from item group by id order by id limit 5;
:x select a.grp, sum(i.qty) from acc a join item i using (id) group by a.grp order by 1 limit 3;
:x select a.id, a.name, i.line from acc a left join item i on i.id = a.id where a.val > 50 order by a.id limit 12;
:x select * from acc where id = 5 and name like 'n%';
:x select id, val from acc order by val desc, id limit 10;
:x select u, id from tx order by u, id;
:x select l.label, count(*) from loc l join acc a on a.grp = l.id group by l.label;
:x select id from acc where exists (select from item i where i.id = acc.id and i.price > 990);
:x select * from ty where p = 1 and f8 > 1.5 and tz > '2024-01-01 00:00+00' and d < '2024-03-01' and iv > '1 day' and ia @> '{1}' and j @> '{"a": 1}';
:x update acc set val = val + 1 where id = 5;
:x update acc set val = val + 1 where grp = 5;
:x delete from item where id < 5 returning id, line;
:x insert into mv (k, v) values (1, 'a'), (200, 'b') on conflict do nothing;
:x update mv set k = k + 100 where k < 20;
alter server s1 options (add async_capable 'true', add use_remote_estimate 'true', add batch_size '10'); alter server s2 options (add async_capable 'true', add use_remote_estimate 'true', add batch_size '10');
:x select grp, count(*), sum(val) from acc group by grp order by grp;
:x select a.grp, sum(i.qty) from acc a join item i using (id) group by a.grp order by 1 limit 3;
:x select id, val from acc where val > 90;
:x insert into acc (id, grp) select g, 1 from generate_series(2001, 2005) g;
