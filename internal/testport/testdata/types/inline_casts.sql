-- user casts in inlined functions and in the columns of a row
\set VERBOSITY verbose
create type en as enum ('a','b','c');
create function e2i(en) returns int language plpgsql as $$ begin return 3; end $$;
create cast (en as int) with function e2i(en) as assignment;
create function sret(en) returns int language sql as $$ select $1 $$;
select sret('c');
create table te (e en); explain (costs off, verbose) select sret(e) from te;
create type ci as (a int, b text);
select row('c'::en, 'x')::ci, row('c'::en, 1.50)::ci; select row('c'::en)::ci;
create table tc (c ci, i int); insert into tc values (row('b'::en, 'y')::ci, 'b'::en); select * from tc;
