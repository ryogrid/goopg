-- Names in a statement of PL/pgSQL: variables, columns, or both (plpgsql_post_column_ref).
create function failing(code text) returns text language plpgsql as $$
declare d text;
begin
  execute code;
  return 'no error';
exception when others then
  get stacked diagnostics d = pg_exception_detail;
  return sqlstate || ' ' || sqlerrm || ' ' || d;
end $$;
create table z (d date, n int);
select failing($q$do $$ declare d date := '2020-01-01'; n int := 5; begin insert into z(d) values (d); insert into z(d, n) values (d, n); insert into z values (d, n); update z set n = n + 1 where z.n = 5; end $$$q$);
create function fz(d date, n int) returns void language plpgsql as $$ begin insert into z(d, n) values (d, n); end $$;
select fz('2021-01-01', 3);
create function fz2(d date, n int) returns void language plpgsql as $$ begin update z set d = fz2.d where z.n = fz2.n; insert into z as q (d,n) values (d, n) returning q.d into d; raise notice '%', d; end $$;
select fz2('2022-01-01', 3);
create table zu (k int primary key, v int);
create function fz3(k int, v int) returns void language plpgsql as $$ begin insert into zu(k, v) values (k, v) on conflict (k) do update set v = excluded.v + 1; end $$;
select failing('select fz3(1, 2)');
create function fz4(p_k int, p_v int) returns void language plpgsql as $$ declare v int := 0; begin insert into zu(k, v) values (p_k, p_v) on conflict on constraint zu_pkey do update set v = excluded.v + 1; select x.v into v from zu x where x.k = p_k; raise notice '%', v; end $$;
select fz4(1, 2); select fz4(1, 5);
do $$ declare n int := 7; begin merge into z using (select 7 as m) s on z.n = s.m when not matched then insert (n) values (n); end $$;
do $$ declare n int := 9; q int; begin with w(n) as (select 1) select w.n into q from w; raise notice '%', q; select t.n into q from (values (3)) as t(n); raise notice '%', q; end $$;
select * from z order by 1,2; select * from zu;
drop table z;
create table z (d date, n int); insert into z values ('2020-01-01', 1), ('2020-01-02', 2);
create function c1(n int) returns int language plpgsql as $$
#variable_conflict use_column
declare r int; begin select count(*) into r from z where n = c1.n; return r; end $$;
create function c2(n int) returns int language plpgsql as $$ -- x
#variable_conflict use_variable
declare r int; begin select count(*) into r from z where n = c2.n; return r; end $$;
select c1(1), c2(1); 
set plpgsql.variable_conflict = use_column;
create function c3(n int) returns int language plpgsql as $$ declare r int; begin select count(*) into r from z where n = 1; return r; end $$;
 select c3(1); reset plpgsql.variable_conflict;
create function c4(p int) returns table(n int, d date) language plpgsql as $$ begin return query select z.n, z.d from z where z.n >= p order by z.n; end $$; select * from c4(1);
create function c5(p int) returns table(n int, d date) language plpgsql as $$ begin return query select n, d from z; end $$; select failing('select * from c5(1)');
create table log (op text, a date, b int, arg text);
create function tr() returns trigger language plpgsql as $$ declare n int := 1; begin
 if tg_op <> 'DELETE' then insert into log select tg_op, new.*, tg_argv[0]; insert into log values (tg_op, new.*, tg_argv[n]); end if;
 if tg_op <> 'INSERT' then insert into log values (tg_op, old.*, array_upper(tg_argv, 1)); end if;
 if tg_op = 'UPDATE' then update log set arg = 'same' where new is not distinct from old and op = 'UPDATE'; insert into log (op, arg) select 'row', new::text || (old.*)::text; end if;
 return null; end $$;
create trigger t after insert or update or delete on z for each row execute function tr('x y', 'b');
insert into z values ('2020-02-02', 5); update z set n = 6 where n = 5; update z set n = n where n = 6; delete from z where n = 6;
select * from log;
do $$ declare r record; t text; k int := 1; begin
 for r in select n, d, array[n, n+1] as arr from z order by n loop
   select r.n || '/' || r.d into t; raise notice '%', t;
   insert into log(op, b) values ('arr', r.arr[2]); insert into log (op, b, a) select 'r', x.n, x.d from z x where x.n = r.n;
   select r.n + 1 into k; raise notice '%', k;
   perform 1 from z where z.n = r.n and z.d = r.d; raise notice '%', found;
   select count(*) into k from (select r.n) s where s.n = r.n; raise notice '%', k;
   select r into t; raise notice '%', t;
 end loop;
 k := 1; select n into t from z order by k desc limit k; raise notice '%', t;
 create temp table tt as select k as kk, r.n; raise notice '%', (select count(*) from tt where kk = k);
 for r in execute 'select 1 as q' loop select r.q into k; end loop;
end $$;
select failing($q$do $$ declare x int := 3; begin create table cc (a int default x); end $$$q$);
do $$ declare x int := 3; begin if exists (select 1 from z where x = 3 and n = 1) then raise notice 'yes'; end if; x := (select n from z where n < x order by n limit 1); raise notice '%', x; if x in (select n from z) then raise notice 'in'; end if; end $$;
select failing($q$do $$ declare n int := 3; begin if exists (select 1 from z where n = 1) then raise notice 'yes'; end if; end $$$q$);
select failing($q$do $$ declare r record; begin select 1 as a into r; insert into z(n) values (r.b); end $$$q$);
do $$ declare b bool := true; f float8 := 1.5; i8 int8 := 5; ne int := -3; nu numeric := 1.10; ts timestamptz := '2020-01-01 00:00+00'; byt bytea := '\x00ff'; u text; j jsonb := '{"a":1}'; ar int[] := '{1,2}'; c char(3) := 'a'; begin
 select pg_typeof(b)::text||pg_typeof(f)||pg_typeof(i8)||pg_typeof(ne)||pg_typeof(nu)||pg_typeof(ts)||pg_typeof(byt)||pg_typeof(u)||pg_typeof(j)||pg_typeof(ar)||pg_typeof(c) into u; raise notice '%', u;
 select ne - 1 || ',' || i8 || ',' || f || ',' || nu || ',' || byt::text || ',' || (j->'a')::text || ',' || ar[2] || ',' || 5-ne into u; raise notice '%', u; end $$;
create type pr as (a int, b text);
create function c6(v pr) returns text language plpgsql as $$ declare w pr; o text; begin w := v; select (w).b || w.a || (v).a into o; insert into log(op) values (w.b); select x.b into o from (select w.*) x; return o || (select w = v)::text; end $$; select c6(row(1,'q'));
select 'a'::text || pg_typeof(1.5), 'b' || 'pg_class'::regclass, 1::regtype || 'x'::text, concat('x', pg_typeof(1)), 'x'::text || 23::regtype::regtype || null, format('%s', pg_typeof(1));
do $$ declare b bool; begin raise notice '%', 'a'::text || pg_typeof(b); raise notice '%', pg_typeof(b); end $$;
do $$ declare b bool; t text; begin t := 'a'::text || pg_typeof(b); raise notice '%', t;  end $$;
do $$ declare b varchar(3); r record; a int[]; begin select 1 as x, null::date as y into r; if pg_typeof(r.y) = 'date'::regtype then raise notice '% % % %', pg_typeof(r), pg_typeof(r.x), pg_typeof(a), pg_typeof(b || 'x'); end if; end $$;
select 'a'::text || pg_typeof(1.5);
select 'a'::text || 1700::regtype;
select 'a'::text || 'pg_class'::regclass::regclass;
select format('%s|%s|%s', pg_typeof(1), 23::regtype, 'pg_class'::regclass);
select concat_ws(',', pg_typeof(1), 23::regtype);
select pg_typeof(1)::text, pg_typeof(null::int[]), pg_typeof(1) = 'integer'::regtype, pg_typeof(1)::oid;
-- tableoid in a stored expression while operators of users exist.
create type u as (a int); create function ueq(u, int) returns bool language sql as 'select ($1).a = $2'; create operator = (leftarg=u, rightarg=int, function=ueq);
create table g1 (a int, b bool GENERATED ALWAYS AS (tableoid = 'g1'::regclass) STORED);
create table g2 (a int, b bool GENERATED ALWAYS AS (tableoid = 'pg_class'::regclass) STORED, check (tableoid <> 0));
create function ucast(u) returns int language sql as 'select ($1).a'; create cast (u as int) with function ucast(u) as implicit;
create table g3 (a int, b bool GENERATED ALWAYS AS (tableoid = 'pg_class'::regclass) STORED);
create table g4 (a int, check (tableoid = 1::oid and a > 1));
insert into g1 values (1); select * from g1; insert into g4 values (2);
