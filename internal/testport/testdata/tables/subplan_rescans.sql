-- The plan of a SubPlan is kept from one outer row to the next, whatever its nodes are.
-- random() keeps results from being used again for equal parameters.
create table o (a int, b int);
insert into o values (1, 1), (2, 0), (3, null), (null, 1), (4, 0), (1, 1), (9, 7);
create table r (id int primary key, k int, v text);
insert into r select g, g % 5, 'v' || g from generate_series(1, 40) g;
insert into r values (50, null, null);
create table e (id int, k int);
analyze o, r, e;
set enable_hashjoin = off;
set enable_mergejoin = off;
-- Materialize, read to its end and not
select a, b, (select count(*) from r x join o p on x.id = p.a and random() >= 0 where p.b = o.b) from o;
select a, b, exists (select 1 from r x join o p on x.k = p.b where p.a = o.a and random() >= 0) from o;
select a, b, (select x.id from r x join o p on x.k < p.b where p.a >= o.a and random() >= 0 order by x.id desc limit 1) from o;
-- Memoize
set enable_material = off;
select a, b, (select count(*) from r x join r y on y.id = x.k where x.id > o.a and y.k <> o.b and random() >= 0) from o;
reset enable_material;
-- a condition that is tested once
select a, b, (select count(*) from r where o.b = 1 and random() >= 0) from o;
select a, b, (select o.a + 1 where o.b = 1 and random() >= 0) from o;
-- rows before IN; NULL elements, no rows, a match before the end
select a, b, (a, b) in (select id, k % 2 from r where k = o.b and random() >= 0) from o;
select a, b, (a, b) not in (select id, k % 2 from r where id > o.a - 1 and random() >= 0) from o;
select a, b, (a, b) in (select id, k from e where e.id = o.a) from o;
select a, b, (a, b) < any (select id, k from r where k = o.b and random() >= 0) from o;
select a, b, (a, b) in (select x.id, y.k from r x join r y on y.id = x.k + 1 where x.k = o.b) from o;
-- DISTINCT ON
select a, b, (select string_agg(id::text, ',') from (select distinct on (k) id from r where id > o.a order by k, id) q where random() >= 0) from o;
select a, b, (select id from (select distinct on (k) k, id from r where id > o.a order by k, id) q where random() >= 0 limit 1) from o;
-- WITH, read twice, not to its end, and one that reads no outer value
select a, b, (with w as materialized (select id from r where k = o.b and random() >= 0) select count(*) from w x join w y using (id)) from o;
select a, b, (with w as materialized (select id from r where k = o.b order by id) select id from w where random() >= 0 limit 1) from o;
select a, b, (with w as materialized (select id, k from r where id < 9) select sum(id) from w where k = o.b and random() >= 0) from o;
select a, b, (with recursive w(n) as (select o.a union all select n + 1 from w where n < 5) select string_agg(n::text, ',') from w where random() >= 0) from o;
with recursive t(n) as (select 1 union all select n + 1 from t where n < 4 and exists (with w as materialized (select id from r where id = t.n) select 1 from w where random() >= 0))
  select n, (with w as materialized (select k from r where id = t.n) select sum(k) from w where random() >= 0) from t;
-- a SubPlan in a SubPlan
select a, b, (select string_agg((select count(*) from r x join o q on x.id = q.a where q.b = p.b and random() >= 0)::text, ',' order by p.a, p.b) from o p where p.a >= o.a) from o;
-- a function that runs its statement again within itself
create function f(n int) returns int language plpgsql as $$
begin
  return (select max(case when (n, 1) in (select id, 1 from r x where x.id = o.a and random() >= 0) then n when n > 0 and o.a = 1 then f(n - 1) end) from o where o.a is not null);
end $$;
select n, f(n) from generate_series(0, 6) n;
drop function f;
drop table o, r, e;
