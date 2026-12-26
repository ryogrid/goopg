-- the right to execute a function that is inlined
create table tr (id int, a int); insert into tr select g, g from generate_series(1, 4) g; grant select on tr to public;
create function sec(int) returns int language sql immutable as 'select $1 + 1000';
create view vsec as select sec(a) s from tr; grant select on vsec to public;
create function psec() returns bigint language plpgsql as 'begin return (select sum(sec(a)) from tr); end';
create function dsec() returns bigint language sql security definer as 'select sum(sec(a)) from tr';
revoke execute on function sec(int) from public;
create role rl_a; create role rl_b;
grant execute on function sec(int) to rl_a;
prepare p as select sum(sec(a)) from tr;
execute p; execute p; execute p; execute p; execute p; execute p; execute p;
select sum(sec(a)) from tr; select sum(sec(a)) from tr; select sum(sec(a)) from tr;
select sum(sec(a)) from tr \bind \g
select sum(sec(a)) from tr \bind \g
select sum(sec(a)) from tr \parse n1
\bind_named n1 \g
select sum(s) from vsec; select sum(s) from vsec;
select psec(); select psec(); select dsec();
set role rl_a;
execute p;
select sum(sec(a)) from tr;
select sum(sec(a)) from tr \bind \g
\bind_named n1 \g
select sum(s) from vsec; select dsec();
set role rl_b;
select sum(sec(a)) from tr;
select sum(sec(a)) from tr \bind \g
select sum(s) from vsec; select dsec();
select sec(1);
reset role;
revoke execute on function sec(int) from rl_a;
set role rl_a;
select sum(sec(a)) from tr;
select sum(sec(a)) from tr \bind \g
select sum(s) from vsec; select dsec();
reset role;
select sum(sec(a)) from tr; execute p; select psec();
create or replace function sec(int) returns int language sql immutable as 'select $1 + 1';
select sum(sec(a)) from tr; execute p; select psec(); select sum(s) from vsec;
\bind_named n1 \g
alter function sec(int) security definer;
execute p;
drop view vsec; drop function sec(int);
execute p;
drop role rl_a, rl_b;
