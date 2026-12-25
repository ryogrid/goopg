-- LIMIT and OFFSET of a sublink that read the query above, over sets, aggregates and
-- window functions
create table a (id int primary key, v int);
insert into a select i, i % 3 from generate_series(1, 6) i;
analyze a;
select (select generate_series(1, 3) limit 1 offset a.v) from a order by id;
select (select generate_series(1, 3) order by 1 desc limit 1 offset a.v) from a order by id;
explain (costs off, verbose) select (select generate_series(1, 3) limit 1 offset a.v) from a;
select (select sum(v) over () from a b limit 1 offset a.v) from a;
select id, (select count(*) from a b limit 1 offset a.v / 2) from a;
select id, (select b.v from a b group by b.v order by 1 limit 1 offset a.v) from a;
select id, (select max(b.id) + a.id from a b group by b.v order by b.v limit a.v / 2) from a order by 1;
select id, (select distinct generate_series(1, b.v) from a b order by 1 limit 1 offset a.v - 1) from a where v > 0 order by 1;
