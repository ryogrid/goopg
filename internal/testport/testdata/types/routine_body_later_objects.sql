-- PL/pgSQL looks only at the syntax of its queries; check_function_bodies turns the checks off.
create function c1() returns int language plpgsql as $$
declare n int;
begin
  insert into later values (1);
  select later_fn(x) into n from later;
  for n in select nocol from later loop null; end loop;
  perform later_fn(1);
  return n + (select count(*) from later);
end $$;
create function c2() returns int language plpgsql as $$ declare a later%rowtype; begin return 1; end $$;
create function c3() returns int language plpgsql as $$ declare a notype; begin return 1; end $$;
create function c4() returns int language plpgsql as $$ begin selct 1; return 1; end $$;
create function c5() returns int language sql as 'select 1 from later';
create function c6() returns int language sql as 'selct 1';
do $$ begin if false then insert into later values (1); end if; end $$;
set check_function_bodies = off;
create function d1() returns int language plpgsql as $$ begin nov := 1; selct 1; end $$;
create function d2() returns int language sql as 'select 1 from later';
create function d3() returns int language sql as 'selct 1';
create procedure d4() language sql as 'insert into later values (1)';
create function d5() returns int return (select nocol from later);
create function d6() returns int language sql begin atomic select 1 from later; end;
select d1();
do $$ begin nov := 1; end $$;
reset check_function_bodies;
create table later (x int, nocol int);
create function later_fn(int) returns int language sql as 'select $1';
select c1();
select d2();
