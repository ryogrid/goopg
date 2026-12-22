# expressions
create function myeq(int,int) returns bool language plpgsql immutable as 'begin return $1 = $2; end'
create function fcat(text,text) returns text language sql immutable strict as 'select $1 || $2'
create function neg3(int) returns int language sql immutable as 'select -3*$1'
create function isum(int,int) returns int language sql as 'select $1+$2'
create operator === (function=int4eq, leftarg=int, rightarg=int)
create operator ==== (function=myeq, leftarg=int, rightarg=int)
create operator !!- (function=neg3, rightarg=int)
create operator +++ (function=isum, leftarg=int, rightarg=int)
create operator *+ (function=fcat, leftarg=text, rightarg=text)
create operator *<> (function=fcat, leftarg=text, rightarg=text)
create schema s
create operator s.=== (function=fcat, leftarg=text, rightarg=text)
create operator @#@ (function=int4um, rightarg=int)
create operator @#% (function=numeric_add, leftarg=numeric, rightarg=numeric)
create operator |<| (function=int4lt, leftarg=int, rightarg=int, restrict=scalarltsel)
create type mood as enum ('a','b')
create type comp as (x int, y int)
create function mm(mood, int) returns text language sql as 'select $1::text || $2'
create function ccmp(comp,comp) returns text language sql as $$select 'comp'$$
create operator + (function=mm, leftarg=mood, rightarg=int)
create operator @> (function=ccmp, leftarg=comp, rightarg=comp)
select 1 === 2, 1 === 1, 1 ==== 1, 2 ==== 1, null === 1
select !!- 4, !!-4, 1 +++ 2 +++ 3, 'a' *+ 'b', 'a' *<> 'b'
select 1 + 2 === 3, 2 * 3 === 6 and true, not 1 === 1, 1 === 1 = true
select 1 === 2::bigint
select 1 === 'x'
select 1 === '1'
select 'a' === 'b'
select 'a' operator(s.===) 'b', 3 operator(public.===) 4, 3 operator(pg_catalog.+) 4
select 1 operator(s.===) 2
select 1 operator(nosuch.===) 2
select 1 ===== 2
select @#@ 5, 1.5 @#% 2, 1::smallint @#% 2.25
select !!- 'a'::text
select 'a'::mood + 1, 1 + 1, '2020-01-01'::date + 1
select 'a'::mood + 'b'::mood
select row(1,2)::comp @> row(1,3)::comp, array[1,2] @> array[1]
select 2 === any(array[1,2]), 2 === all(array[1,2]), 2 ==== any('{1,2}'), 2 ==== any(array[1,null]), null ==== any(array[]::int[]), 5 === any(null)
select 1 +++ any(array[1])
select 1 === any(3)
create table t (a int, b int, m mood, c text)
insert into t select i, i%3, 'a', 'c'||i from generate_series(1,10) i
analyze t
select a from t where a === b order by 1
select a from t where a === any(array[2,4]) order by 1
select count(*), a === b from t group by a === b order by 2
select b === 1, sum(a)::int +++ 1 from t group by b order by 1, 2
select a, (row_number() over (order by a))::int === 2 from t limit 2
select (sum(a) over ())::int +++ 1 from t limit 1
select x.a, y.a from t x join t y on x.a ==== y.b order by 1,2
select 1 from t where a +++ b
explain (costs off, verbose) select a === b from t where a === 1 and b ==== a
set search_path = 'pg_catalog'
explain (costs off) select * from public.t where a operator(public.===) 1
reset search_path
prepare p(int) as select a from t where a === $1
execute p(3)
prepare p2 as select a from t where a === $1
execute p2(3)
select parameter_types from pg_prepared_statements where name='p2'
create operator @@@ (leftarg=int, rightarg=int, function=int4eq, commutator=@@@@)
select 1 @@@@ 2
select count(*) from t
select t.* from t limit 1
select 2*-1, 2*+1, 3*@ -2
do $$ begin if 1 === 1 then raise notice 'yes'; end if; end $$
update t set c = c *+ 'z' where a === 1 returning c
select a from t order by b +++ a desc limit 3
