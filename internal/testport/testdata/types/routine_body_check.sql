-- CREATE FUNCTION, DO and CREATE RULE analyze the bodies; errors point into the statement.
create table t(a int);
create function f1() returns int language sql as $$ select 1; select nocol from t $$;
set check_function_bodies = off;
create function f1() returns int language sql as $$ select 1; select nocol from t $$;
create function f2() returns int language sql as $$ select 1/0 $$;
create function f3(x int) returns int language sql as $$ select notab.x from t $$;
create function f4() returns int language sql as $$ selec 1 $$;
set check_function_bodies = on;
select f1();
select f2();
create function p1() returns int language plpgsql as $$
begin
  return nocol;
end $$;
select p1();
create function p2() returns int language plpgsql as $$
declare x int;
begin
  select nocol into x from t;
  return x;
end $$;
select p2();
create function p3() returns int language plpgsql as $$
declare x int := nofn(1);
begin
  x := x + 'a'::int;
  return x;
end $$;
select p3();
create function p4() returns int language plpgsql as $$
declare x int;
begin
  x := 1 + nocol;
  return x;
end $$;
select p4();
create function p5() returns int language plpgsql as $$
begin
  if nocol > 1 then return 1; end if;
  return 2;
end $$;
select p5();
create function p6() returns int language plpgsql as $$
begin
  insert into t values ('x');
  return 2;
end $$;
select p6();
create function p7() returns int language plpgsql as $$
begin
  perform nofn(1);
  return 2;
end $$;
select p7();
create function p8() returns int language plpgsql as $$
begin
  execute 'select nocol from t';
  return 2;
end $$;
select p8();
create function p9() returns int language plpgsql as $$
declare r record;
begin
  for r in select nocol from t loop null; end loop;
  return 2;
end $$;
select p9();
create function p10() returns int language plpgsql as $$
begin
  retrun 2;
end $$;
create function p11() returns int language plpgsql as $$
begin
  x := 2;
end $$;
create function p12() returns int language plpgsql as $$
begin
  select 1 frm t t t;
end $$;
do $$ begin perform nocol; end $$;
do $$ begin insert into nota values (1); end $$;
do $$ begin raise notice '%', nocol; end $$;
do $$ declare x int; begin x := 'a'; end $$;
do $$ declare x int; begin x := 1/0; end $$;
do $$ declare x int; begin update t set nocol = 1; end $$;
do $$ begin return 1; end $$;
do $$ begin foo; end $$;
create rule r1 as on insert to t do also select nocol from t;
create rule r1 as on insert to t do also insert into nota values (1);
create rule r1 as on insert to t where new.nocol > 1 do instead nothing;
create rule r1 as on insert to t do also (select 1; select nofn(2));
create view v1 as select nocol from t;
create function fa() returns int begin atomic select nocol from t; end;
create function fr() returns int return nocol;
create table q("B" text, b text);
insert into q values ('big', 'small');
create function a1() returns text begin atomic select "B" from q; end;
create function a2() returns bit(3) return b'101';
select a1(), a2();
create function a3(x int, out y int) language sql as $$ select $1 + x + a4.x from q $$;
create function a5(anyelement) returns int language sql as $$ select nocol from q $$;
create function a6(anymultirange) returns anyelement language sql as $$ select lower($1) + upper($1) $$;
create function a7(anyenum) returns int language sql as $$ select nocol from q $$;
create procedure a6() language sql as $$ insert into q values (1, 2, 3) $$;
create function a7(x int) returns int language sql as 'select ''a'' || nofn(x)';
create function a8() returns int language plpgsql as $$
declare r record;
begin
  select 1 into nov;
end $$;
create function a9(p int) returns int language plpgsql as $$
declare x int;
begin
  p := 1; x := 2;
  for nov in select 1 loop null; end loop;
end $$;
create function a10() returns trigger language plpgsql as $$
begin
  new := old; tg_op := 'a';
  if 1 + then null; end if;
end $$;
