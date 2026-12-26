-- The type of a column as the type of an argument.
create domain dt as timestamp;
create table t5 (a int, b text, "C" dt, d int[]);
create function ft(t5.a%type) returns t5.b%type language sql as 'select $1::text';
create function ft2(x public.t5.a%type, out y t5."C"%type) language sql as 'select null::timestamp';
create function ft5(variadic x t5.d%type) returns int language sql as 'select $1[1]';
create function ft7(x int) returns setof t5.a%type language sql as 'select 1';
create procedure pt(x t5.a%type) language sql as 'select 1';
\set VERBOSITY terse
create function ft3(x t5.nosuch%type) returns int language sql as 'select 1';
create function ft4(x nosuch.a%type) returns int language sql as 'select 1';
\set VERBOSITY default
\df ft*
\df pt
select ft(1), ft5(3, 4);
alter function ft(t5.a%type) rename to ftr;
alter table t5 alter a type text;
drop function ftr(int);
