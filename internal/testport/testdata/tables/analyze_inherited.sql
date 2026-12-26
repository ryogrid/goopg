-- ANALYZE takes the statistics of a tree from the rows of all its members, and
-- a scan of the tree is estimated with them.
create table pt (a int, b text, c int) partition by range (a);
create table pt1 partition of pt for values from (0) to (1000);
create table pt2 (c int, b text, a int);
alter table pt attach partition pt2 for values from (1000) to (2000);
create table pt3 partition of pt for values from (2000) to (3000) partition by list (c);
create table pt3a partition of pt3 for values in (0, 1, 2);
create table pt3b partition of pt3 default;
insert into pt select i, 'v' || i % 4, i % 10 from generate_series(0, 2999) i;
create table par (x int, y text);
create table kid (z int) inherits (par);
create table grandkid () inherits (kid);
insert into par select i, 'par' from generate_series(1, 100) i;
insert into kid select i, 'kid', i from generate_series(101, 400) i;
insert into grandkid select i, 'grandkid', i from generate_series(401, 500) i;
create view s as
  select tablename, attname, inherited, null_frac, avg_width, n_distinct,
         left(most_common_vals::text, 40) as mcv
    from pg_stats where schemaname = 'public';
create view r as
  select relname, relkind, reltuples, sign(relpages) as pages from pg_class
   where relname in ('pt', 'pt1', 'pt2', 'pt3', 'pt3a', 'pt3b', 'par', 'kid', 'grandkid');

analyze pt;
select * from s order by 1, 2, 3;
select * from r order by 1;
analyze par;
select * from s where tablename in ('par', 'kid', 'grandkid') order by 1, 2, 3;
select * from r order by 1;

-- only the rows of a plan
create function est(q text) returns setof text language plpgsql as $$
declare l text;
begin
  for l in execute 'explain ' || q loop
    return next regexp_replace(l, 'cost=.* (rows=\d+) width=\d+', '\1');
  end loop;
end $$;
create table one (a int, x int);
insert into one select i, i from generate_series(1, 300) i;
analyze one;
select * from est('select * from pt join one using (a)');
select * from est('select * from par join one using (x)');
select * from est('select c, count(*) from pt group by c');
select * from est('select b, c, count(*) from pt group by b, c');
select * from est('select * from pt where c = 3');
select * from est('select y, count(*) from par group by y');
-- one member is left: the statistics are still those of the tree
select * from est('select * from pt join one using (a) where pt.a < 1000');

-- the parent itself is not vacuumed, its tree is analyzed
insert into pt select i, null, 77 from generate_series(0, 2999) i;
vacuum (analyze) pt;
select * from s where tablename = 'pt' order by 1, 2, 3;
select * from r where relname like 'pt%' order by 1;
-- its statistics stay if there are no rows any more
truncate pt;
analyze pt;
select * from s where tablename = 'pt' order by 1, 2, 3;
select * from r where relname like 'pt%' order by 1;
-- a parent without children
create table lone (a int) partition by list (a);
analyze lone;
analyze verbose lone;
alter table one alter a set (n_distinct = 5, n_distinct_inherited = 7);
create table onekid () inherits (one);
analyze one;
select * from s where tablename like 'one%' order by 1, 2, 3;

-- a join of partitions is estimated with their statistics
create table j1 (a int, b int) partition by range (a);
create table j1a partition of j1 for values from (0) to (250);
create table j1b partition of j1 for values from (250) to (600);
create table j2 (a int, b int) partition by range (b);
create table j2a partition of j2 for values from (0) to (250);
create table j2b partition of j2 for values from (250) to (600);
insert into j1 select i, i % 25 from generate_series(0, 599, 2) i;
insert into j2 select i % 25, i from generate_series(0, 599, 3) i;
analyze j1, j2;
set enable_partitionwise_join = on;
select * from est('select * from j1 join j2 on j1.a = j2.b where j1.b = 0');
select * from est('select * from j2 where a = b');
