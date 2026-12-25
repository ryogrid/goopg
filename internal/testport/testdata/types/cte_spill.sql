-- The rows of a WITH query and of a recursion that do not fit in work_mem.
create function lines(q text) returns setof text language plpgsql as $$
declare l text;
begin
  for l in execute 'explain (analyze, costs off, timing off, summary off, buffers off) ' || q loop
    return next regexp_replace(regexp_replace(l, '(Memory|Disk): \d+', '\1: N', 'g'), 'quicksort|external merge|external sort', 'sort');
  end loop;
end $$;
create function ends(q text) returns setof text language sql as $$ select regexp_replace(l, 'Maximum Storage: \d+', 'Maximum Storage: N') from lines(q) l $$;
create table t as select g as a, repeat(chr(97 + g % 26), g % 40) as s from generate_series(1, 5000) g;
create sequence s;
create function side(i int) returns int volatile language plpgsql as $$ begin raise notice 'side %', i; return i; end $$;
select lines('with x as materialized (select 1 as a) select * from x');
select ends('with x as materialized (select a, s from t) select count(*) from x');
select ends('with x as materialized (select a, s from t) select * from x limit 3');
select ends('with x as materialized (select a from t where a < 100) select * from x a join x b using (a)');
select ends('with x as materialized (select a from t where a < 100) select (select count(*) from x), (select max(a) from x) from x limit 1');
select lines('with recursive r(n) as (select 1 union all select n + 1 from r where n < 10) select count(*) from r');
select lines('with recursive r(n) as (select 1 union select n % 3 + 1 from r) select * from r');
-- each row is computed once, when the first scan needs it
with x as materialized (select side(g) as a from generate_series(1, 9) g) select * from x limit 2;
with x as materialized (select side(g) as a from generate_series(1, 3) g) select p.a, q.a from x p, x q where q.a = p.a limit 2;
with x as materialized (select nextval('s') as a from generate_series(1, 20) g) select count(*) from x p join x q using (a);
select nextval('s');
set work_mem = '64kB';
select ends('with x as materialized (select a, s from t) select count(*) from x');
select ends('with recursive r(n) as (select 1 union all select n + 1 from r where n < 10) select count(*) from r');
select ends('with recursive r(n, s) as (select a, s from t union all select n + 5000, s from r where n < 20000) select count(*) from r');
with x as materialized (select a, s from t) select count(*), sum(p.a), sum(length(q.s)) from x p join x q on q.a = p.a + 1 or q.a = p.a - 1000 and p.a % 1000 = 0 where p.a % 97 = 0 or p.a = 5000;
with x as materialized (select a, s from t) select p.a, md5(string_agg(q.s, ',' order by q.a)) from generate_series(1, 3) p(a), x q where q.a % 7 = p.a group by p.a order by 1;
with x as materialized (select a, s from t) select a, (select s from x y where y.a = z.a - 30) from x z where a in (31, 2000, 4999, 60) order by a desc;
select p.a, y.* from generate_series(1, 3) p(a), lateral (with x as materialized (select a, s from t where t.a % 3 >= p.a - 1) select count(*), sum(x.a), min(z.a) from x join x z using (a)) y order by 1;
select p.a, (with x as materialized (select a, s from t where t.a % 3 >= p.a - 1) select count(*) + sum(x.a) from x join x z using (a)) y from generate_series(1, 3) p(a) order by 1;
with recursive r(n, s) as (select a, s from t union all select n + 5000, s || 'x' from r where n < 20000) select count(*), sum(n), sum(length(s)) from r;
with recursive r(n, s) as (select a, s from t union select n % 7000 + 1000, s from r where n < 20000) select count(*), sum(n), sum(length(s)) from r;
with recursive r(n) as (select a from t union all (with c as materialized (select n + 5000 as n from r where n < 20000) select x.n from c x join c y using (n))) select count(*), sum(n) from r;
create table u(a int, s text);
with i as (insert into u select * from t returning a, s) select count(*), sum(p.a), sum(length(q.s)) from i p join i q using (a);
with i as (update u set a = a + 1 returning a, s), d as (delete from t where a % 2 = 0 returning a) select (select count(*) from i), (select sum(a) from d), (select max(length(s)) from i);
select ends('with i as (update u set a = a + 1 returning a, s) select count(*) from i');
select ends('with i as (update u set a = a + 1 returning a, s) select 1');
select count(*), sum(a) from u;
-- a query that only another one reads, after the main plan
create table v(a int, s text);
create table w(a int);
with i as (insert into v select * from u returning a), j as (insert into w select a from i returning a) select 1;
with recursive j as (insert into w select a from i returning a), i as (insert into v select * from u returning a) select 1;
select (select count(*) from v), (select count(*) from w), (select sum(a) from w);
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
begin;
declare c cursor for with x as materialized (select a, s from u) select count(*) over (), x.a from x, x y where x.a = y.a and y.a < 9;
declare d scroll cursor for with recursive r(n, s) as (select a, s from (select * from u order by a) u union all select n + 5000, s from r) select n from r;
fetch 2 from c;
fetch 2 from d;
move 30000 in d;
fetch 1 from d;
fetch absolute 3 from d;
select count(*) > 0 as files from pg_ls_dir('base/pgsql_tmp', true, false);
close c;
close d;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
commit;
with x as materialized (select a, s from u) select sum(1 / (4000 - x.a)) from x, x y where x.a = y.a;
with recursive r(n, s) as (select a, s from u union all select n + 5000, s from r) select sum(1 / (17000 - n)) from r;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
set statement_timeout = 300;
with recursive r(n, s) as (select a, s from u union all select n + 5000, s from r) select count(*) from r;
reset statement_timeout;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
do $$ declare r record; n int := 0; begin
  for r in with x as materialized (select a, s from u) select x.a from x, x y where x.a = y.a loop n := n + 1; exit when n = 7; end loop;
  raise notice '% %', n, (select count(*) from pg_ls_dir('base/pgsql_tmp', true, false));
end $$;
