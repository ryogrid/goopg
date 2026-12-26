-- Views over renamed tables and functions in the plans of all statements.
create schema s; create table s.t(a int primary key, b int); create table u(a int, c int); insert into s.t select g, g from generate_series(1,9) g; insert into u select g, g from generate_series(1,9) g;
create function s.f(int) returns int language plpgsql stable as 'begin return $1; end';
create view v as select t.a, u.c, s.f(t.b) as fb from s.t join u on t.a = u.a where s.f(u.c) > 2;
create view w as select x.a from s.t x, s.t where x.a = t.b; create view up as select a, b from s.t where a < 100 with check option;
update up set b = 5 where a = 3 returning *; insert into up values (200, 1); insert into up values (50, 1);
alter table s.t rename to t9; alter schema s rename to s9;

select * from v where a = 5; with r as (insert into up values (60, 2) returning *) select * from r;
prepare p as select count(*) from v; execute p; alter table s9.t9 rename a to aa; execute p; alter function s9.f(int) rename to ff; execute p;

merge into up using u on up.a = u.a when matched then update set b = 100; select count(*) from up where b = 100;
copy (select * from w order by 1 limit 2) to stdout; create table ctas as select * from v; \d ctas
create materialized view mm as select * from v; refresh materialized view mm; \d+ mm
create temp table tmp1 (x int default s9.ff(3)); create temp view tv as select * from tmp1; insert into tmp1 default values; select * from tv;
create recursive view rv(n) as values (1) union all select n+1 from rv where n < 3; select * from rv;
create view ord as select a, row_number() over (partition by c order by a) from u where c in (select aa from s9.t9) group by a, c having count(*) > 0 order by a limit 3; select * from ord;
create view lat as select l.* from u, lateral (select u.a + 1 as z, s9.ff(u.c) as q) l where exists (select 1 from s9.t9 where t9.aa = u.a) order by 1 limit 2; select * from lat;
alter table u rename to u2; select * from ord; select * from lat;
create view un as select a from u2 union select aa from s9.t9 except select 60; alter table u2 rename a to a2; select count(*) from un;
