-- the input functions run when a line is read; CONTEXT names the line and the column
\set SHOW_CONTEXT always
set datestyle = 'ISO, MDY';
create schema s1; set search_path = s1;
create domain pos as int check (value > 0); create type en as enum ('a','b'); create type co as (a int, b float8);
create table t (a int, f float8, u uuid, p pos, e en, n numeric(3,1), c co, ar int[], d date);
copy t(a) from stdin;
x
\.
copy t(f) from stdin;
1.5
abc
\.
copy t(u) from stdin;
abc
\.
copy t(p) from stdin;
1
-1
\.
copy t(p) from stdin csv;
"q"
\.
copy t(e) from stdin;
c
\.
copy t(n) from stdin;
1000
\.
copy t(c) from stdin;
(1,x)
\.
copy t(ar) from stdin;
{1,x}
\.
copy t(d) from stdin;
2020-13-45
\.
copy t(a, f) from stdin;
1
\.
copy t(a, f) from stdin;
1	2	3
\.
copy t(a) from stdin;
aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
\.
copy t(a) from stdin csv;
"1
\.
create table k (a int primary key check (a < 100), b text not null);
copy k from stdin;
1	x
200	y
\.
copy k from stdin;
1	x
2	\N
\.
copy k from stdin;
1	x
2	y
1	z
\.
copy k(a) from stdin;
1
\.
create function tn() returns trigger language plpgsql as $$ begin raise notice '% % % %', tg_when, tg_level, tg_op, case when tg_level = 'ROW' then new.a end; if tg_level = 'ROW' and new.a = 7 then raise exception 'seven'; end if; return new; end $$;
create trigger bs before insert on k for each statement execute function tn();
create trigger asx after insert on k for each statement execute function tn();
copy k from stdin;
1	x
2	y
\.
copy k from stdin;
q	x
\.
create trigger br before insert on k for each row execute function tn();
copy k from stdin;
11	x
12	y
\.
copy k from stdin;
11	x
\.
copy k from stdin;
7	x
\.
drop trigger br on k; create trigger ar after insert on k for each row execute function tn();
copy k from stdin;
21	x
22	y
\.
copy k from stdin;
7	x
\.
create table pt (a int, b text) partition by list (a); create table pt1 partition of pt for values in (1); create table pt2 partition of pt for values in (2);
create trigger br before insert on pt2 for each row execute function tn();
copy pt from stdin;
1	x
2	y
3	z
\.
copy t(a) from stdin (on_error ignore, log_verbosity verbose);
x
1
y
\.
copy t(a) from stdin (on_error ignore, reject_limit 1);
x
y
\.
copy k from stdin where a / 0 = 1;
50	x
\.
create table df (a int, b int default 1/(random()*0)::int); 
copy df(a) from stdin;
1
\.
create function cpf() returns void language plpgsql as $$ begin copy k from '/nosuch'; end $$; select cpf();
copy k from stdin (format csv, header match);
a,c
1,2
\.
copy k from stdin;
\N	x
\.
create table fk (a int references k); copy fk from stdin;
99
\.
copy t(a, f) from stdin (delimiter ',');
1,\N
99999999999,1
\.
copy t(a) from stdin csv;
,
\.
copy t(a) from stdin csv;
""
\.
-- WHERE, CHECK, triggers and partitions see values of the column's type
create schema s2; set search_path = s2;
create table f1 (f float8 check (f < 9.5), g float4, u uuid, j jsonb, i inet, a int[], v varchar(3), c char(4), p point, m macaddr, b bytea, bt bit(3), o oid, h text[], js json, x xml);
copy f1(f) from stdin;
10
\.
copy f1(f) from stdin;
1e1
\.
copy f1(f,g) from stdin;
2	1e0
 3 	0x10
nan	1
\.
copy f1(f) from stdin where f > 2;
10
\.
copy f1(g) from stdin where g > 2;
10
1e2
1
\.
copy f1(g) from stdin where g = 100;
1e2
\.
copy f1(u) from stdin where u = 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11';
A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11
{a0eebc999c0b4ef8bb6d6bb9bd380a11}
\.
copy f1(j) from stdin where j = '{"a":1,"b":2}';
{"b":2,"a":1}
\.
copy f1(i) from stdin where i = '10.0.0.1/32';
10.0.0.1/32
\.
copy f1(a) from stdin where a = '{1,2}';
{ 1, 2 }
{01,2}
\.
copy f1(v) from stdin where length(v) < 4;
abcd
\.
copy f1(v) from stdin where length(v) < 4;
abc 
\.
copy f1(c) from stdin where c = 'a';
a
\.
copy f1(m) from stdin where m = '08:00:2b:01:02:03';
08002b:010203
\.
copy f1(b) from stdin where b = 'abc'::bytea;
\\x616263
abc
\.
copy f1(bt) from stdin;
1010
\.
copy f1(p) from stdin where p[0] = 1;
1,2
\.
copy f1(p) from stdin;
1;2
\.
copy f1(j) from stdin;
{"a"
\.
copy f1(js) from stdin;
{"a"
\.
copy f1(i) from stdin;
300.1.1.1
\.
copy f1(m) from stdin;
zz
\.
copy f1(v) from stdin;
abcdef
\.
copy f1(c) from stdin;
abcdef
\.
copy f1(b) from stdin;
\\xzz
\.
copy f1(o) from stdin where o = 5;
5
x
\.
copy f1(h) from stdin where h = '{a,b}';
{ a , "b" }
{a
\.
select f,g,u,j,i,a,v,c,p,m,b,bt,o,h from f1;
create table fk (f float8 primary key, g uuid); copy fk from stdin;
1	A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11
1.0	A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11
\.
create table fp (f float8) partition by range (f); create table fp1 partition of fp for values from (0) to (9.5); create table fp2 partition of fp for values from (9.5) to (100); copy fp from stdin;
10
5e0
\.
select tableoid::regclass, * from fp;
create function tf() returns trigger language plpgsql as $$ begin raise notice '% % %', new.f + 1, new.u, new.a; new.f := new.f * 2; return new; end $$;
create trigger t before insert on f1 for each row execute function tf();
copy f1(f, u, a) from stdin;
1.50	A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11	{ 1 , 2 }
abc	A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11	{ 1 , 2 }
\.
create table gn (f float8, g float8 generated always as (f * 2) stored, h boolean generated always as (f > 9.5) stored); copy gn(f) from stdin;
1e1
\.
select * from gn;
-- line numbers, files, functions, binary
create schema s3; set search_path = s3;
create table t (a int, b text, d int default 5);
copy t(a,b) from stdin csv;
1,"x
y"
2,"x
y
z"
q,z
\.
copy t(a,b) from stdin csv;
1,x
2,"x
y
z"
q,z
\.
copy t(a,b) from stdin (format csv, header);
"a
b",c
q,z
\.
copy t(a,b) from stdin (format csv, header);
a,b
1,"x
y
\.
copy t(a,b) from stdin;
1	x\
y
q	x
\.
copy t(a,b) from stdin (default '\D');
\D	x
\.
copy t(a,d) from stdin (default '\D');
1	\D
x	\D
\.
copy t(a,b) from stdin (encoding 'LATIN1');
1	é
q	é
\.
copy t from '/nosuch/x'; copy t to 'rel'; copy t to '/nosuch/x'; copy t from '/tmp'; copy t to '/tmp'; copy t from 'rel';
create function f1() returns text language plpgsql as $$ declare n int; begin copy t to '/tmp/goopg_copy_XX'; get diagnostics n = row_count; delete from t; copy t from '/tmp/goopg_copy_XX'; return n || ' ' || found; end $$;
select f1(); select count(*) from t;
create function f2() returns void language plpgsql as $$ begin copy t to stdout; end $$; select f2();
create function f3() returns void language plpgsql as $$ begin execute 'copy t from stdin'; end $$; select f3();
create function f4() returns void language sql as $$ copy t to stdout $$;  select f4();
create function f5() returns void language sql as $$ copy t(a) to '/tmp/goopg_copy_XY' $$;  select f5();
create function f6() returns void language plpgsql as $$ begin copy t(b) from '/tmp/goopg_copy_XY'; copy t(d) from '/tmp/goopg_copy_XX';  end $$; select f6();
do $$ begin copy (select 1/0) to '/tmp/goopg_copy_XZ'; end $$;
do $$ declare n int; begin execute 'copy (select generate_series(1,5)) to ''/tmp/goopg_copy_XZ'''; get diagnostics n = row_count; raise notice '%', n; end $$;
copy t(a) to '/tmp/goopg_copy_B' (format binary); copy t(b) from '/tmp/goopg_copy_B' (format binary); create table u (a uuid, b int, c text); copy u(a) from '/tmp/goopg_copy_B' (format binary); copy u(a, b) from '/tmp/goopg_copy_B' (format binary);
create domain pos as int check (value > 100); create table dm (a pos, b pos not null default 101); copy dm(a) from '/tmp/goopg_copy_B' (format binary);
create table dd (a pos default 5, b int); copy dd(b) from stdin;
1
\.
copy dd(a, b) from stdin (default 'D');
200	1
D	2
\.
copy dd(a,b) from stdin (on_error ignore);
1	1
200	x
\N	3
201	4
\.
select * from dd;
set datestyle = 'SQL, DMY'; create table dt (d date); copy dt from stdin csv;
13/02/2020
\.
select * from dt;
\! rm -f /tmp/goopg_copy_XX /tmp/goopg_copy_XY /tmp/goopg_copy_XZ /tmp/goopg_copy_B
reset datestyle;
create schema s4; set search_path = s4;
create table a (f float8, g float4, h float8);
copy a from stdin;
1e400	1	1
\.
copy a from stdin;
1	1e40	1
\.
copy a from stdin;
1	1e-60	1
\.
copy a from stdin;
nan	-inf	 Infinity 
0x1F	1_0.5	-0
\.
copy a from stdin;
nan	-inf	 Infinity 
0x1F	10.5	-0
1	2	
\.
copy a from stdin;
nan	-inf	 Infinity 
9007199254740993	16777217	-0
.5	5.	1e-320
\.
copy a from stdin;
0x1F	1	1
\.
copy a from stdin;
1	1	1x
\.
select * from a; create unique index on a (f); copy a from stdin;
0.50	1	1
\.
