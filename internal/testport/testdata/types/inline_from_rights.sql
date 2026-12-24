-- rights: the tables of an inlined body are read as the caller, and the plan is not shared
create table sec (id int, v text); insert into sec values (1, 'secret');
create function fs1() returns setof sec language sql stable as 'select * from sec';
create function fs2() returns setof sec language sql stable security definer as 'select * from sec';
create function fs3() returns setof int language sql stable as 'select 1';
revoke execute on function fs3() from public;
create view vs as select * from fs1();
create role r7b_reader; grant select on vs to r7b_reader;
select * from fs1(); select * from fs1(); select * from fs1(); select * from fs3(); select * from fs3(); select * from fs3();
set role r7b_reader;
select * from fs1(); select * from fs2(); select * from fs3();
-- a function in a view stays a call here, whose error has a CONTEXT
\set SHOW_CONTEXT never
select * from vs;
\set SHOW_CONTEXT errors
prepare p1 as select * from fs1(); execute p1;
do $$ declare r record; begin select * into r from fs1(); exception when insufficient_privilege then raise notice '%', sqlerrm; end $$;
reset role;
grant select (id) on sec to r7b_reader; set role r7b_reader; select id from fs1(); reset role;
grant select on sec to r7b_reader; set role r7b_reader; select * from fs1(); select * from vs; reset role;
revoke select on sec from r7b_reader; set role r7b_reader; select * from fs1(); reset role;
grant execute on function fs3() to r7b_reader; set role r7b_reader; select * from fs3(); reset role;
revoke execute on function fs3() from r7b_reader; set role r7b_reader; select * from fs3(); reset role; select * from fs3();
create schema hid; create table hid.t (id int); insert into hid.t values (5); create function fh() returns setof int language sql stable as 'select id from hid.t'; grant select on hid.t to r7b_reader;
select * from fh(); set role r7b_reader; select * from fh(); reset role;
insert into sec select id + 10, v from fs1(); update sec set v = f.v || 'x' from fs1() f where sec.id = f.id + 10; select * from sec order by id;
drop owned by r7b_reader; drop role r7b_reader;
create or replace function fs1() returns setof sec language sql stable as 'select * from sec where id = 2'; select * from fs1();
drop view vs; drop function fs1(); select * from fs1();
