-- the pointer to a value out of line is not aligned, whatever the type of the column is
create type eco as (a int, b text);
create table ea (id int, w int, b text, c eco, d int8[], e path, f text);
insert into ea select 1, 0, 'q', row(1, (select string_agg(md5(g::text), ',') from generate_series(1, 300) g))::eco,
  (select array_agg(g * 7919 % 1000003) from generate_series(1, 3000) g), '[(1,2),(3,4)]', 'end';
select id, w, b, length((c).b), md5(d::text), e, f from ea;
update ea set w = null;
select id, w, b, length((c).b), md5(d::text), e, f from ea;
update ea set b = 'qqq', id = null;
select id, w, b, length((c).b), md5(d::text), e, f from ea;
-- at each offset: out of line, compressed in the row, and short
create table ed (n int, b text, d int8[], f text);
insert into ed select n, repeat('x', n), d, 'end' from ea, generate_series(0, 8) n;
insert into ed select 10 + n, repeat('x', n), array_fill(7::int8, array[2000]), 'end' from generate_series(0, 8) n;
insert into ed select 20 + n, repeat('x', n), '{1,2}', 'end' from generate_series(0, 8) n;
create view eds as select n, length(b) l, cardinality(d) c, md5(d::text), f from ed order by n;
select * from eds;
update ed set b = b || 'yy';
select count(*), sum(l), count(distinct md5), min(f), max(f) from eds;
-- the tuples that ALTER TABLE, CLUSTER and VACUUM write
alter table ed add column z int8[] default '{5}';
drop view eds;
alter table ed alter column b type varchar using b || 'z';
select count(*), sum(length(b)), count(distinct d), min(f), max(f) from ed;
alter table ed drop column b;
alter table ed add column y float8 default random();
vacuum full ed;
create index ed_n on ed (n);
cluster ed using ed_n;
select n, cardinality(d), md5(d::text), f, z, y between 0 and 1 from ed order by n;
-- sort, hash, COPY and a partition
set work_mem = 64;
select count(*), count(distinct s) from (select md5(d::text) s from (select d, f from ed order by f, d offset 0) x) y;
select count(*) from ed a join ed b on a.d = b.d;
select cardinality(d), count(*) from ed group by d order by 1, 2;
reset work_mem;
create table ep (b text, d int8[]) partition by list (b);
create table ep1 partition of ep for values in ('a');
create table ep2 (d int8[], b text);
alter table ep attach partition ep2 for values in ('bbb');
insert into ep select 'a', d from ed where n = 1;
update ep set b = 'bbb';
select tableoid::regclass, b, md5(d::text) from ep;
create unique index on ep1 (b);
insert into ep1 select 'a', d from ed where n = 1;
insert into ep1 values ('a', '{1}') on conflict (b) do update set b = 'a', d = ep1.d || 1::int8;
select b, cardinality(d) from ep1;
