-- P18-176: a time of day times or divided by a number
create table tt(t time, z timetz, n int, f float8, s text); insert into tt values ('10:00', '10:00+00', 2, 1.5, 'x');
select t * n, n * t, t / n, t * f, f * t, t * 2.5, t * '2', '2' * t, t / '2', t * n::int8, t * (n + 1), (t * n) + t, pg_typeof(t * n) from tt;
select '10:00'::time * '2'::int, '3'::float8 * '1:00'::time, ('1:00'::text)::time * 2;
select sum(t * n), max(t) * 2, t * count(*) from tt group by t;
select t * t from tt;
select z * 2 from tt;
select 2 / t from tt;
select t % 2 from tt;
select t * s from tt;
select t * null, null * t, t / null from tt;
create view vt as select t * n as a, 2 * t as b from tt; select * from vt; select pg_get_viewdef('vt'); explain (costs off, verbose) select t * n, 2 * t, t / 2 from tt where t * n > '1 hour';
do $$ declare t time := '1:00'; begin raise notice '% % %', t * 2, 1.5 * t, t / 2; end $$;
create table a(id int); insert into a values (1), (2);
select id, extract(epoch from '1 day'::interval)::int * '1 s'::interval::time as c2 from a;
select id, 2 * '1 s'::interval::time as c2, unnest('{1}'::int[]) from a;
select id, '10:00'::time * 2, '10:00'::time * 1.5, '10:00'::time / 2, id * '1 s'::interval::time from a;
select distinct 2 * '10:00'::time from a; select max(id) * '10:00'::time from a; select id * '10:00'::time from a group by id order by 1 desc limit 1;
