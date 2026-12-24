-- The assignment casts of float8 in PL/pgSQL and in rows.
create function f1(inout a numeric) language plpgsql as 'begin a := 1/7.0::float8; end'; select f1(1);
create function f2(out a numeric) language plpgsql as 'declare g float8 := 1/7.0::float8; begin a := g; end'; select f2();
create function f3() returns numeric language plpgsql as 'declare a numeric; begin a := 1/7.0::float8; return a; end'; select f3();
create function f4() returns numeric language plpgsql as 'declare a numeric; begin select 1/7.0::float8 into a; return a; end'; select f4();
create function f5() returns numeric language plpgsql as 'declare a numeric := 1/7.0::float8; b int := 2.5::float8; begin b := b + 0.5::float8; return a + b; end'; select f5();
create function f6() returns table(a numeric, b int) language plpgsql as 'begin return query select 1/7.0::numeric, 1; a := 1/7.0::float8; b := 2.5::float8; return next; end'; select f6();
create function f7() returns text language plpgsql as 'declare x record; n numeric[]; begin for x in select 1/7.0::float8 as v loop n[1] := x.v; end loop; return n::text; end'; select f7();
create type c7 as (n numeric, i int); create function f8() returns c7 language plpgsql as 'declare x c7; begin x.n := 1/7.0::float8; x.i := 2.5::float8; return x; end'; select f8();
create function f9() returns c7 language plpgsql as 'declare x c7; begin select 1/7.0::float8, 2.5::float8 into x; return x; end'; select f9();
create function f10() returns c7 language plpgsql as 'declare x c7; begin x := row(1/7.0::float8, 2.5::float8); return x; end'; select f10();
create procedure p1(inout a numeric) language plpgsql as 'begin a := 1/7.0::float8; end'; call p1(1);
create procedure p2(inout a numeric) language sql as 'select 1/7.0::float8'; call p2(1); call p1(1/3.0::float8);
create table fl(f float8, g float4, a float8[], h float8); insert into fl values (1/7.0::float8, 0.1, array[1/7.0::float8,2.5], 2.5); alter table fl alter f type numeric, alter g type numeric, alter a type numeric[], alter h type int; select * from fl;
alter table fl alter f set default 1/3.0::float8; insert into fl(h) values (1); select f from fl; alter table fl add z numeric default 1/7.0::float8; select z from fl;
create table tr(n numeric, i int); create function tf() returns trigger language plpgsql as 'begin new.n := 1/7.0::float8; new.i := 2.5::float8; return new; end'; create trigger t before insert on tr for each row execute function tf(); insert into tr values (1,1); select * from tr;
select array_agg(x)::numeric[] from (values (1/7.0::float8)) v(x); select row(1/7.0::float8, 2.5::float8)::c7; insert into tr select (row(1/7.0::float8, 2.5::float8)::c7).*;
select array['a'::text] is distinct from '{ a }', array['a'] || '{ b }', '{ b }' || array['a'], array[1] || '{ 2 }', array_cat(array['a'], '{ b }'), array[1,2] is not distinct from '{1, 2}', '{ a }' is distinct from array['a'], array[1/7.0::float8] || array[1::numeric];
 select row(2.5, 2.5)::c7, row(null, 1.4::float4)::c7, row('1.50', '7')::c7, (1.5::float8, 3.5::float8)::c7; insert into tr values (0,0); create table cc7(c c7); insert into cc7 values (row(1/7.0::float8, 2.5));  update cc7 set c = row(1/3.0::float8, 6.5::float8); select * from cc7; 
create function s1(numeric, int) returns text language sql as 'select $1::text || $2'; select s1((1/7.0::float8)::numeric, 1); 
create function z1(a int) returns int language plpgsql as 'declare i int; j int; begin select 2.5, a * 1.5 into i, j; return i * 100 + j; end'; select z1(3); create function z2() returns int language plpgsql as 'declare i int; begin execute ''select 2.5::float8'' into i; return i; end'; select z2(); create function z3() returns text language plpgsql as 'declare i int; r text; begin for i in select x from (values (2.5),(3.5)) v(x) loop r := concat(r, i); end loop; return r; end'; select z3(); create function z5() returns date language plpgsql as 'declare d date; begin select timestamp ''2020-02-02 10:00'' into d; return d; end'; select z5();

create function g10() returns c7 language plpgsql as 'declare x c7; begin x := row(1/7.0::float8, 2.5::float8); return x; end'; select g10();
create function g12() returns text language plpgsql as 'declare x c7; begin x := (1/7.0::float8, 2.5::float8); return x; end'; select g12();
create function g13() returns text language plpgsql as 'declare x c7 := row(1/7.0::float8, 2.5::float8); begin return x; end'; select g13();
create function g14() returns c7 language sql as 'select row(1/7.0::float8, 2.5::float8)'; select g14(); create function h7() returns text language plpgsql as 'declare x record; n numeric; begin for x in select 1/7.0::float8 as v loop n := x.v; end loop; return n::text; end'; select h7();
create function h8() returns text language plpgsql as 'declare x record; n numeric[]; begin for x in select 1/7.0::float8 as v loop n[1] := x.v; end loop; return n::text; end'; select h8();
create function h9() returns text language plpgsql as 'declare n numeric[]; begin n[1] := 1/7.0::float8; return n::text; end'; select h9();
create function h10() returns text language plpgsql as 'declare n numeric[]; begin n := array[1/7.0::float8]; return n::text; end'; select h10();
