-- the operand of CASE, NULLIF and IS DISTINCT FROM is evaluated once, also with an operator = of a user
\set VERBOSITY terse
create schema rn; set search_path = rn, public;
create domain foodomain as text; create domain arrdomain as int[];
create sequence s;
create function volfoo(text) returns foodomain as 'begin perform nextval(''s''); return $1::foodomain; end' language plpgsql volatile;
create function inline_eq(foodomain, foodomain) returns boolean as 'SELECT CASE $2::text WHEN $1::text THEN true ELSE false END' language sql;
create function make_ad(int,int) returns arrdomain as 'declare x arrdomain; begin perform nextval(''s''); x := array[$1,$2]; return x; end' language plpgsql volatile;
create function ad_eq(arrdomain, arrdomain) returns boolean as 'begin return array_eq($1, $2); end' language plpgsql;
create type comp as (a int, b int);
create function mkcomp(int, int) returns comp as 'begin perform nextval(''s''); return row($1, $2)::comp; end' language plpgsql volatile;
create function comp_eq(comp, comp) returns boolean as 'select ($1).a = ($2).a' language sql;
create operator = (procedure = inline_eq, leftarg = foodomain, rightarg = foodomain);
create operator = (procedure = ad_eq, leftarg = arrdomain, rightarg = arrdomain);
create operator = (procedure = comp_eq, leftarg = comp, rightarg = comp);
create function calls() returns bigint as 'declare n bigint; begin n := (select case when is_called then last_value else 0 end from s); perform setval(''s'', 1, false); return n; end' language plpgsql;
select calls();
\echo case
select case volfoo('bar') when 'foo'::foodomain then 'is foo' else 'is not foo' end;
select calls();
select case volfoo('bar') when 'foo'::foodomain then 'is foo' when 'bar'::foodomain then 'is bar' else 'neither' end;
select calls();
select case make_ad(1,2) when array[2,4]::arrdomain then 'wrong' when array[2,5]::arrdomain then 'still wrong' when array[1,2]::arrdomain then 'right' end;
select calls();
select case make_ad(1,2) when array[2,4]::arrdomain then 'wrong' end;
select case mkcomp(1,2) when row(2,2)::comp then 'two' when row(1,9)::comp then 'one' when null then 'null' end;
select calls();
\echo nullif
select nullif(make_ad(1,2), array[2,3]::arrdomain), nullif(make_ad(1,2), array[1,2]::arrdomain), nullif(volfoo('a'), null);
select calls();
select nullif(mkcomp(1,2), row(1,3)::comp), nullif(mkcomp(1,2), row(2,3)::comp), nullif(null::comp, mkcomp(1,2));
select calls();
\echo distinct
select mkcomp(1,2) is distinct from mkcomp(1,3) a, mkcomp(1,2) is distinct from mkcomp(2,3) b, mkcomp(1,2) is not distinct from mkcomp(1,3) c, mkcomp(1,2) is distinct from null d, null is not distinct from mkcomp(1,2) e, mkcomp(null,null) is distinct from null f, mkcomp(null,1) is distinct from mkcomp(null,1) g;
select calls();
select volfoo('a') is distinct from volfoo('b') a, volfoo('a') is distinct from volfoo('a') b, volfoo(null) is not distinct from volfoo(null) c;
select calls();
\echo in, between
select volfoo('a') in ('b'::foodomain, 'a'::foodomain), volfoo('a') not in ('b'::foodomain, 'c'::foodomain), volfoo('a') = any (array['b','a']::foodomain[]);
select calls();
select volfoo('b') between 'a' and 'c', nextval('s') between 1 and 100;
select calls();
\echo nested
select case volfoo('a') when (case volfoo('x') when 'x'::foodomain then 'a' else 'b' end)::foodomain then case volfoo('y') when 'z'::foodomain then 1 when nullif(volfoo('y'), 'q'::foodomain) then 2 end else 3 end;
select calls();
select case case volfoo('a') when 'a'::foodomain then volfoo('n') else volfoo('m') end when 'm'::foodomain then 1 when 'n'::foodomain then case when mkcomp(1,1) is distinct from mkcomp(2, case volfoo('k') when 'k'::foodomain then 5 end) then 20 else 21 end end;
select calls();
create function both(foodomain, foodomain) returns text as 'select case $1 when $2 then ''same'' when nullif($2, $1) then ''never'' else ''other'' end' language sql;
select both('a', 'a'), both('a', 'b'), both('a', null), both(volfoo('a'), volfoo('a')), case volfoo('a') when both('a', 'b')::foodomain then 1 when both('a', 'c')::foodomain then 2 else 3 end;
create table t (id int, f foodomain, c comp, a arrdomain); insert into t values (1,'a',(1,1),'{1,2}'),(2,'b',(2,1),'{2}'),(3,null,null,null),(4,'a',(1,5),'{1,2}');
create table u (f foodomain, n int); insert into u values ('a',10),('b',20),('b',21);
\echo sublinks and columns
select id, case f when (select min(u.f::text)::foodomain from u) then 'min' when (select max(u.f::text)::foodomain from u where u.n > t.id) then (select string_agg(n::text, ',' order by n) from u where u.f::text = t.f::text) else 'none' end from t order by id;
select id, case (select x.f from t x where x.id = t.id + 1) when 'a'::foodomain then 1 when 'b'::foodomain then 2 else 0 end from t order by id;
select id, case volfoo(f::text) when (select f from u limit 1) then 'x' when 'b'::foodomain then (select 'n' || sum(n) from u where u.n > t.id) end from t order by id;
select calls();
select case c when row(1,7)::comp then 'one' else 'other' end k, count(*), min(case volfoo(f::text) when 'a'::foodomain then id end) from t group by case c when row(1,7)::comp then 'one' else 'other' end order by k;
select id, sum(case f when 'a'::foodomain then 1 else 0 end) over (order by id), case max(f::text) over ()::foodomain when 'b'::foodomain then 'B' end from t order by id;
select id from t where case volfoo(f::text) when 'a'::foodomain then true end order by id;
select id from t where nullif(c, row(1,0)::comp) is null and f is distinct from 'b'::foodomain order by id;
select t.id, x.id from t left join t x on t.c is not distinct from x.c and case t.f when x.f then true end order by 1, 2;
select calls();
\echo prepared, PL/pgSQL
prepare p(foodomain, foodomain) as select case $1 when $2 then 'same' when 'z' then 'z' else 'other' end, nullif($1, $2), $1 is distinct from $2; execute p('a','a'); execute p('a','b'); execute p('z',null);
do $$ declare v foodomain := 'a'; w comp := row(1,2); r text; begin r := case volfoo('a') when v then 'yes' else 'no' end; raise notice '%', r; raise notice '% %', nullif(w, row(1,5)::comp), mkcomp(3,3) is distinct from w; case volfoo('b') when v then raise notice 'v'; when 'b'::foodomain then raise notice 'b'; else raise notice 'else'; end case; end $$;
select calls();
\echo views
create view v as select id, case f when 'a'::foodomain then 1 when 'b'::foodomain then 2 end k, nullif(c, row(1,0)::comp) n, c is distinct from row(2,2)::comp d, c is not distinct from row(2,2)::comp e from t; select * from v order by id;
\echo plans
explain (verbose, costs off) select case f when 'a'::foodomain then 1 when 'b'::foodomain then 2 else 0 end, nullif(c, row(1,0)::comp), a is distinct from '{1}'::arrdomain, a is not distinct from '{1}'::arrdomain from t;
\echo parallel
create table big as select g id, ('v' || g % 3)::foodomain f, row(g % 5, g)::comp c from generate_series(1, 2000) g; analyze big;
create function pfoo(foodomain) returns foodomain as 'begin return $1; end' language plpgsql parallel safe; alter function inline_eq parallel safe; alter function comp_eq parallel safe;
set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set min_parallel_table_scan_size = 0;
select sum(case pfoo(f) when 'v1'::foodomain then 1 when 'v2'::foodomain then 100 else 0 end), count(nullif(c, row(3,0)::comp)), count(*) filter (where c is distinct from row(id % 3, 1)::comp) from big;
select count(*) from big a join big b on a.id = b.id and case pfoo(a.f) when b.f then true end;
set client_min_messages = warning; drop schema rn cascade;
select array_lt(array[1],array[2]), array_ne(array[1],array[2]), array_ge(array[1],array[2]), array_gt('{1}',array[2]), array_le(array[1],'{2}'), arraycontains(array[1],array[1]), arrayoverlap(array[1],array[2]), arraycontained(array[1],array[1,2]), array_eq(null, array[1]);
