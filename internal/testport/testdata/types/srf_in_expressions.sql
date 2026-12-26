-- a set-returning function anywhere in an expression of the select list gives its rows
create function e0() returns setof int language sql as 'select 1 where false'; create function e2() returns setof int language sql as 'select 1 union all select 2'; create function e3() returns setof int language sql stable as 'select 1 where false';create function e4() returns setof int language plpgsql as 'begin return; end';
select e0() is null; select e2() is null; select e2()+1; select e3() is null; select e4() is null; select coalesce(e0(), 5);
drop function e0,e2,e3,e4;
create function s2() returns setof int language sql as 'select 1 union all select null'; create table t(a int[]); insert into t values ('{1,2}'), ('{}'), (null);
select s2() is not null, s2() is null; select unnest(array[1,null]) is null; select generate_series(1,3) in (1,3); select row(generate_series(1,2), 5); select array[generate_series(1,2)]; select generate_series(1,2) is distinct from 1;
select unnest(a) is null, a from t; select extract(year from generate_series('2020-1-1'::timestamp, '2022-1-1', '1 year')); select nullif(unnest(a), 1), greatest(unnest(a), 2) from t;
select 'x' || g from (select unnest(a) is null as g from t) s; select count(*) from (select unnest(a) is null from t) s; select unnest(array['a','b']) like 'a'; select unnest(a) = any(array[1]) from t;
explain (verbose, costs off) select unnest(a) is null from t; select unnest(a) is null as n, count(*) from t group by 1 order by 1; select distinct unnest(a) is null from t; select unnest(a) is null from t order by 1 limit 1;
drop table t; drop function s2;
