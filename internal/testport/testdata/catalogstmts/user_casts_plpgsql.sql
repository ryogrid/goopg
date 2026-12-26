-- User casts in PL/pgSQL, SQL functions, boolean contexts and EXECUTE; $1.f.
create type en as enum ('a','b','c');
create type c1 as (x int, y text);
create type c2 as (p int, q text);
create type ci as (i int, e en);
create function en2int(en) returns int language plpgsql stable as $$ begin raise notice 'en2int %', $1; return case $1::text when 'a' then 1 when 'b' then 2 else 3 end; end $$;
create function int2en(int) returns en language sql immutable as $$ select (array['a','b','c'])[$1]::en $$;
create function c1c2(c1) returns c2 language sql as $$ select row($1.x * 10, $1.y || '!')::c2 $$;
create function en2b(en) returns bool language sql immutable as $$ select $1 = 'a'::en $$;
create function fld(c1) returns int language sql as $$ select $1.x + 1 $$;
create function fld2(c1) returns text language sql as $$ select $1.y $$;
create function star(c1) returns table(a int, b text) language sql as $$ select $1.* $$;
select fld(row(4,'k')::c1), fld2(row(4,'k')::c1);
select * from star(row(4,'k')::c1);
create cast (en as int) with function en2int(en) as assignment;
create cast (int as en) with function int2en(int) as assignment;
create cast (c1 as c2) with function c1c2(c1) as assignment;
create cast (en as bool) with function en2b(en) as assignment;
create table t(id int, e en, i int, c c2, b bool);
insert into t values (1,'a',1), (2,'b',2), (3,'c',3), (4,null,null);
-- boolean contexts
select id from t where e order by id;
select id from t where not e order by id;
select id from t where e and id < 3;
select case when e then 'yes' else 'no' end from t order by id;
select e, count(*) from t group by e having e;
select a.id from t a join t b on a.e and b.id = 1;
select count(*) filter (where e) from t;
-- plpgsql
do $$ declare i int; e en; c c2; r c1; begin  e := 'b'; i := e; raise notice 'i %', i;  e := 3; raise notice 'e %', e;  r := row(1,'z'); c := r; raise notice 'c %', c;  i := e::int + 1; raise notice 'i %', i;  select t.e into i from t where id = 1; raise notice 'i %', i;  select 2 into e; raise notice 'e %', e;  i := (select t.e from t where id = 3); raise notice 'i %', i;  e := 'a'; if e then raise notice 'true'; end if;  while e loop e := 2; end loop; raise notice 'e %', e;  execute 'select $1' into i using e; raise notice 'i %', i; end $$;
create function ret(en) returns int language plpgsql as $$ begin return $1; end $$;
select ret('c');
create function rets(en) returns setof int language plpgsql as $$ begin return next $1; return next 7; end $$;
select * from rets('c');
create function sret(en) returns int language sql as $$ select $1 $$;
create function srets() returns setof int language sql as $$ select e from t order by id $$;
select * from srets();
create function sretc(c1) returns c2 language sql as $$ select $1 $$;
select sretc(row(1,'z')), (sretc(row(1,'z'))).p;
-- rows
select row('b'::en, 3)::ci;
insert into t(id, c) values (9, row('b'::en, 'x'));
select id, c from t where id = 9;
create table d(id int primary key, i int default 'b'::en, a int[], e en);
update d set a[1] = 'c'::en;
update d set (i, id) = ('a'::en, 5);
update d set (i, id) = (select 'b'::en, 6);
merge into d using t on d.id = t.id when not matched and t.id < 3 then insert (id, i, e) values (t.id, t.e, t.id);
select * from d order by id;
insert into d(id, i) select id + 100, e from t where id < 4;
select * from d order by id;
-- prepared
prepare p(en) as select $1::int; execute p('b'); execute p(3); deallocate p;
prepare p2(int) as select $1; execute p2('c'::en);
-- volatile/strict and null
select null::en::int is null;
-- not found again
drop cast (en as int);
select 'a'::en::int;
insert into t(i) values ('a'::en);
alter table t alter i type en using i::en;
alter table t alter i type en;
