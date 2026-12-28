create domain dom as int check (value <> 99);
create domain dom2 as dom;
create domain domi as int[];
create domain domi2 as domi check (cardinality(value) < 4);
create domain domc as char(4)[];
create domain dv as varchar(5);
create domain doma as dom[];
create domain dt as text[];
create type cp as (i domi, a dom[], d dom, ia domi[], c domc);
create domain dcp as cp;
create domain dcpa as cp[];
create table t(k int, d dom, d2 dom2, i domi, i2 domi2, c domc, v dv, da doma, a dom[], a2 dom2[], ia domi[], ca domc[], va dv[], x int[], xx int[], ch char(4)[], r cp, ra cp[], dr dcp, dra dcpa, tt dt);
insert into t values
 (1, 1, 2, '{1,2}', '{3}', '{ab,c}', 'v', '{4,5}', '{6,7}', '{8}', '{"{1,2}","{3}"}', '{"{a}"}', '{q}', '{9}', '{{1,2},{3,4}}', '{x,yz}', row('{1}', '{2}', 3, '{"{4}"}', '{e}'), array[row('{1}', '{2}', 3, null, null)::cp], row('{5}', null, 6, null, null), array[row(null, null, 7, null, null)::cp], '{t1,t2}'),
 (2, 5, 6, '{7,8,9}', '{1,2,3}', '{}', 'w', '{}', '{1}', '{2,3}', null, null, '{r,s}', null, null, '{abcd}', null, null, null, null, '{}'),
 (3, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null, null);
create view attrs as select c.relname, attnum as n, attname, attndims as nd, atttypmod as tm, format_type(atttypid, atttypmod) as type, typname from pg_attribute a join pg_class c on c.oid = attrelid join pg_type y on y.oid = atttypid where attnum > 0 and c.relname <> 'attrs' and relkind in ('r', 'v', 'm', 'f', 'p', 'c') and relnamespace in (select oid from pg_namespace where nspname in ('public') or nspname like 'pg_temp%');
create function dump(rel text) returns table (l text) language sql as $$ select attname || ' ' || nd || ' ' || tm || ' ' || type || ' ' || typname from attrs where relname = rel order by n $$;
select * from dump('t');
select typname, typtypmod, typbasetype::regtype, typelem::regtype from pg_type where typname in ('dom', 'dom2', 'domi', 'domi2', 'domc', 'dv', 'doma', 'dcp', 'dcpa', 'dt') order by 1;
select * from dump('cp');
create table ctas as table t; select * from dump('ctas'); select * from ctas order by k;
select * into sinto from t; select * from dump('sinto'); select count(*) from sinto;
create table nodata as select * from t with no data; select * from dump('nodata');
create view vw as select * from t; select * from dump('vw'); select * from vw order by k;
create materialized view mv as select * from t; select * from dump('mv'); select * from mv order by k;
create table lk (like t); select * from dump('lk');
create table inh () inherits (t); select * from dump('inh'); drop table inh;
create temp table tmp as select * from t; select * from dump('tmp'); select i, i2, c, da, ia, dra from tmp order by k;
insert into ctas select * from t; insert into lk select * from t; insert into ctas (i, ia) values ('{5,6}', '{"{7}"}'); select i, ia, i[2], (ia[1])[1] from ctas where k is null;
create table un as select * from t union all select * from t; select * from dump('un'); select i, i2, c, ia, da from un where k = 1;
create table un2 as select i, i2, c from t union select i, i2, c from t; select * from dump('un2'); select * from un2 order by 1;
create table un3 as select i, i2, da from t union all select '{1}'::int[], '{2}'::int[], '{3}'::int[]; select * from dump('un3'); select * from un3;
create table un4 as select i from t union all select i2 from t; select * from dump('un4');
create table un5 as select i from t except select i from t where k = 1; select * from dump('un5');
create table va as values ('{1}'::domi, '{"{2}"}'::domi[], '{3}'::dom[], '{ab}'::domc), ('{4}'::domi, null, null, '{c}'::domc); select * from dump('va'); select * from va;
create table va2 as select * from (values ('{1}'::domi, '{1}'::doma), ('{4}'::int[], '{5}'::doma)) w(p, q); select * from dump('va2');
create table ca as select case when k = 1 then i else i end c1, case when k = 1 then i else x end c2, coalesce(i, i) c3, coalesce(i, x) c4, coalesce(i2, i2) c5, case when k = 1 then a else a end c6, coalesce(ia, ia) c7, coalesce(da, da) c8, nullif(i, i2) c9, coalesce(c, c) c10, greatest(d, d) c11, greatest(i, i) c12 from t; select * from dump('ca'); select * from ca;
create table sq as select * from (select i, i2, a, ia, c, da, dra, r from t) s; select * from dump('sq'); select * from sq;
create table ct as with w as (select i, i2, a, ia, c, da from t), m as materialized (select * from w) select * from m; select * from dump('ct'); select * from ct;
create table rc as with recursive w as (select 1 as n, i, da from t where k = 1 union all select n + 1, i, da from w where n < 3) select * from w; select * from dump('rc'); select * from rc;
create table ju as select * from (select i, i2, c, k from t) p join (select i, i2, c, v from t) q using (i, i2, c); select * from dump('ju'); select * from ju order by k;
create table jf as select * from (select i, k from t where k < 3) p full join (select i, v from t where k > 1) q using (i); select * from dump('jf'); select * from jf order by k;
create table jl as select p.i, q.a, q.ia, q.da from t p left join t q on q.k = p.k + 1; select * from dump('jl'); select * from jl;
create function f1() returns domi language sql as $$ select '{1,2}'::int[] $$;
create function f2() returns setof domi language sql as $$ select i from t $$;
create function f3() returns table (i domi, a dom[], ia domi[], c domc) language sql as $$ select i, a, ia, c from t $$;
create function f4() returns setof t language sql as $$ select * from t $$;
create function f5(out o domi2, out p doma) language plpgsql as $$ begin o := '{1}'; p := '{2}'; end $$;
create function f6(domi) returns domi language sql as $$ select $1 $$;
create function f7(cp) returns cp language sql as $$ select $1 $$;
create table fn as select f1() c1, f6(i) c2, (f7(r)).i c3, (f7(r)).a c4, (r).ia c5, (r).c c6 from t; select * from dump('fn'); select * from fn;
create table fn2 as select * from f2(); select * from dump('fn2'); select * from fn2;
create table fn3 as select * from f3(); select * from dump('fn3'); select * from fn3;
create table fn4 as select * from f4(); select * from dump('fn4'); select count(*) from fn4;
create table fn5 as select * from f5(); select * from dump('fn5'); select * from fn5;
create table ag as select min(i) c1, max(i2) c2, max(a) c3, array_agg(d) c4, array_agg(i) c5, min(d) c6, min(da) c7, min(c) c8, array_agg(k) c9, count(i) c10, min(v) c11 from t where k = 1; select * from dump('ag'); select * from ag;
create table gr as select i, i2, a, count(*) n from t group by i, i2, a; select * from dump('gr'); select * from gr order by 1;
create table gs as select i, da, count(*) n from t group by rollup (i, da); select * from dump('gs'); select * from gs order by 1, 2, 3;
create table di as select distinct i, c from t; select * from dump('di'); select * from di order by 1;
create table wi as select first_value(i) over (order by k) c1, lag(i2) over (order by k) c2, lag(a) over (order by k) c3, max(i) over (order by k) c4, last_value(ia) over () c5, nth_value(da, 1) over (order by k) c6 from t; select * from dump('wi'); select * from wi;
create table su as select i[1] c1, i2[1] c2, a[1] c3, a[1:1] c4, i[1:2] c5, ia[1] c6, (ia[1])[2] c7, c[1] c8, da[1] c9, da[1:2] c10, xx[1][2] c11, ch[1] c12, tt[1] c13, dra[1] c14, (dra[1]).d c15, va[1] c16, ca[1] c17, a2[1] c18, ia[1:1] c19 from t; select * from dump('su'); select * from su;
create table us as select unnest(i) c1, unnest(a) c2, unnest(da) c3, unnest(c) c4, unnest(i2) c5 from t; select * from dump('us'); select * from us;
create table us2 as select * from t, unnest(i, a, ia, c, da) u(p, q, s, w, y) where k = 1; select l from dump('us2') offset 21; select p, q, s, w, y from us2;
create table us3 as select u.* from t, unnest(ia) with ordinality u(p, n); select * from dump('us3'); select * from us3;
create table op as select i || 5 c1, i || i2 c2, array_append(a, 3::dom) c3, array_cat(i, x) c4, a || a c5, array_remove(i, 1) c6, array[d, d] c9, i::int[] c10, x::domi c11, array(select i from t) c12, array(select d from t) c13, (select i from t where k = 1) c14 from t where k = 1; select * from dump('op'); select * from op;
create table rw as select r, ra, dr, dra, row(i, a) from t; 
create table rw as select r, ra, dr, dra, (dr).i, (dr).d, (ra[1]).a from t; select * from dump('rw'); select * from rw;
with ins as (insert into lk (k, i, i2, a, ia, da, c) values (10, '{1}', '{2}', '{3}', '{"{4}"}', '{5}', '{f}') returning i, i2, a, ia, da, c) select pg_typeof(i), pg_typeof(i2), pg_typeof(a), pg_typeof(ia), pg_typeof(da), pg_typeof(c), ins.* from ins;
insert into lk (k, i, i2, ia) values (11, '{1}', '{2}', '{"{4}"}') returning *; update lk set i[2] = 7, i2 = i2 || 4 where k = 11 returning i, i2, ia; delete from lk where k = 11 returning i, ia, c;
insert into ctas (i2) values ('{1,2,3,4}'); insert into ctas (d) values (99); insert into ctas (a) values ('{99}'); insert into ctas (da) values ('{99}'); insert into lk (i2) values ('{1,2,3,4}');
select i, i2, c, v, da, a, a2, ia, ca, va, x, xx, ch, r, ra, dr, dra from t \gdesc
select * from vw \gdesc
select i, a, ia from t union all select i, a, ia from t \gdesc
select f1(), min(i), array_agg(d), array_agg(a) from t \gdesc
insert into lk (k) values (12) returning i, i2, a, ia, da, c \gdesc
select pg_typeof(i), pg_typeof(i2), pg_typeof(c), pg_typeof(da), pg_typeof(a), pg_typeof(ia), pg_typeof(dr), pg_typeof(dra), pg_typeof(i[1]), pg_typeof(ia[1]), pg_typeof(da[1]) from ctas where k = 1;
select pg_typeof(i), pg_typeof(i2), pg_typeof(c), pg_typeof(da), pg_typeof(a), pg_typeof(ia), pg_typeof(dr), pg_typeof(dra) from vw where k = 1;
alter table ctas add column n1 domi, add column n2 domi[], alter column i type int[], alter column x type domi, alter column a type doma; select * from dump('ctas'); select i, x, a, n1, n2 from ctas order by k;
create table pt (k int, i domi, ia domi[], x int[]) partition by list (k); create table pt1 partition of pt for values in (1); select * from dump('pt'); select * from dump('pt1'); insert into pt values (1, '{1}', '{"{2}"}'::domi[], '{3}'); select * from pt;
create view vv as select * from vw; create table cc as select * from vv; select * from dump('vv'); select * from dump('cc'); select i, ia, da, c, dra from cc order by k;
create or replace view vw as select * from t; alter view vv rename column i to j; select * from dump('vv'); select pg_get_viewdef('vv'::regclass, true);
refresh materialized view mv; select i, ia from mv order by k;
