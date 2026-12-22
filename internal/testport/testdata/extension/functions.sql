create function d1(a int, b int default 5, c text default 'x') returns text language sql as 'select a::text||b||c';
select d1(1);
select d1(1,2);
select * from d1(7);
create function d2(a int default 3, out x int, out y text) returns setof record language sql as 'select a, ''r'' union all select a+1, null';
select * from d2();
select * from d2(9);
select d2();
select * from d2(a => 4);
create function d3(a int default 3) returns int language plpgsql as 'begin return a*2; end';
select d3(), d3(4);
select * from d3();
create schema s1; create function s1.d4() returns setof int language sql as 'select 1';
select * from s1.d4();
select s1.d4();
\df d[0-9]
create function ext_gc(check_conn boolean default false, out a text, out b bool) returns setof record as 'postgres_fdw','postgres_fdw_get_connections_1_2' language c strict parallel restricted;
\df ext_gc
\sf ext_gc
create role rr; grant create on schema public to rr; set role rr; create function xx() returns int language c as 'postgres_fdw','postgres_fdw_handler'; create function xx() returns int language internal as 'int4pl'; reset role;
revoke create on schema public from rr; drop role rr;
\c
\df
\sf ext_gc
select d3();
