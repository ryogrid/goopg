-- Every way a value can take on a domain type, against NOT NULL and CHECK.
\set SHOW_CONTEXT never
create domain pos as int check (value > 0);
create domain nn as text not null;
create domain pos2 as pos check (value < 10);
create domain vc as varchar(3);
create domain posa as int[] check (value[1] > 0);
create type comp as (p pos, t text);
create domain dcomp as comp check ((value).t <> 'bad');

-- casts
select 1::pos, null::pos, '1'::pos, 5::pos2, 'abcd'::vc, 'abc '::vc, '{1,2}'::posa;
select 0::pos;
select '0'::pos;
select 0::pos2;
select 10::pos2;
select null::nn;
select '{0}'::posa;
select '{1,-1}'::pos[];
select array[1, -1]::pos[];
select '{NULL}'::nn[];
select '(1,a)'::comp, row(1, 'a')::comp;
select '(-1,a)'::comp;
select row(-1, 'a')::comp;
select '(1,bad)'::dcomp;

-- the operators of the base type
select 1::pos + 1, -(3::pos), 1::pos = '-1', 'ab'::vc || 'cd', '{1,2}'::posa || 3;
select x + 1 from (select 5::pos as x) s;

-- arguments, defaults and results of SQL functions
create function f(pos) returns int language sql as 'select $1';
create function fn(nn) returns int language sql as 'select length($1)';
create function fa(pos[]) returns int language sql as 'select 1';
create function fd(a int, b pos default 7) returns int language sql as 'select $1 + $2';
create function g(int) returns pos language sql as 'select $1';
create function gn(text) returns nn language sql as 'select $1';
create function gn2() returns nn language sql as 'select ''a'' where false';
create function gs(int) returns setof pos language sql as 'select $1 union all select 1';
select f(3), fd(1), fd(1, 2), g(3), gn('a');
select f(-1);
select f(null);
select fn(null);
select fa('{1,-1}');
select fd(1, -2);
select g(-1);
select gn(null);
select gn2() is null;
select * from gs(3);
select * from gs(-3);

-- PL/pgSQL
do $$ declare v pos := -1; begin end $$;
do $$ declare v nn := 'a'; begin v := null; end $$;
do $$ declare v pos := 1; begin v := 5; raise notice '%', v; v := v - 5; end $$;
do $$ declare v pos := 1; begin begin v := -1; exception when check_violation then raise notice 'kept %', v; end; end $$;
do $$ declare v pos := 1; begin select 3 into v; raise notice '%', v; select -3 into v; end $$;
do $$ declare v pos := 1; begin execute 'select -3' into v; end $$;
do $$ declare v pos[] := '{1,2}'; begin v[2] := 3; raise notice '%', v; v[1] := -1; end $$;
do $$ declare c comp; begin c := row(1, 'a,b'); c.p := 5; raise notice '% %', c, c.t; c.p := -1; end $$;
do $$ declare c comp; begin c.p := 5; raise notice '%', c; end $$;
do $$ declare v pos := 1; begin declare v text := 'inner'; begin raise notice '%', v; end; raise notice '%', v; end $$;
do $$ begin for i in 1..2 loop declare n int := 0; begin n := n + i; raise notice '%', n; end; end loop; end $$;
create function p(x pos) returns pos language plpgsql as $$ begin return x - 5; end $$;
create function pn(x int) returns setof pos language plpgsql as $$ begin return next x; return next 1; end $$;
create function pq(x int) returns setof pos language plpgsql as $$ begin return query select x::pos; end $$;
select p(7);
select p(3);
select p(-3);
select * from pn(2);
select * from pn(-2);
select * from pq(2);
select * from pq(-2);

-- columns
create table t (id int, a pos, b nn default 'x', c pos[], d comp, e pos2 default 3);
insert into t values (1, 1, 'a', '{1}', '(1,a)', 1);
insert into t (id) values (2);
insert into t (id, a) values (3, -1);
insert into t (id, b) values (3, null);
insert into t (id, c) values (3, array[1, -1]);
insert into t (id, c) values (3, array[-1]);
insert into t (id, d) values (3, row(-1, 'a'));
insert into t (id, e) select 3, 10;
update t set a = -1 where id = 1;
update t set b = null;
update t set c[2] = -1 where id = 1;
update t set c[2] = 4 where id = 1;
copy t (id, a) from stdin;
4	-1
\.
prepare ins(int, pos) as insert into t (id, a) values ($1, $2);
execute ins(5, 5);
execute ins(5, -5);
select * from t order by id;

-- ALTER TABLE and ALTER DOMAIN look at the rows that exist
create table u (a text);
insert into u values ('1'), ('-1');
alter table u alter a type pos using a::int;
delete from u where a = '-1';
alter table u alter a type pos using a::int;
insert into u values (-1);
insert into u values (null);
alter domain pos set not null;
alter domain pos add constraint big check (value > 100);
drop table t;
alter domain pos set not null;
alter domain pos add constraint big check (value > 100);
delete from u where a is null;
alter domain pos set not null;
insert into u values (null);
alter domain pos add constraint big check (value > 100) not valid;
insert into u values (50);
alter domain pos validate constraint big;
alter domain pos validate constraint none;
create table v (a pos[]);
alter domain pos add check (value > -7);
