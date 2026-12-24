-- An object takes the name of one that the same transaction dropped.
create schema sy; set search_path=sy;
create table p(a int primary key, b text); insert into p values (1,'old'); create table p_new(a int primary key, b text); insert into p_new values (2,'new');
begin; drop table p; alter table p_new rename to p; select * from p; commit; select * from p; \d p
create table p2(a int); insert into p2 values (5); begin; drop table p; alter table p2 rename to p; select * from p; rollback; select * from p; select * from p2;
begin; alter table p rename to p_old; alter table p2 rename to p; insert into p values (6); drop table p_old; select * from p; commit; select * from p;
create view v as select 1 as x; create view v2 as select 2 as x; begin; drop view v; alter view v2 rename to v; select * from v; commit; select * from v;
create sequence s; create sequence s2 start 50; begin; drop sequence s; alter sequence s2 rename to s; select nextval('s'); commit; select nextval('s');
create table t(a int, b int); create index i on t(a); create index i2 on t(b); begin; drop index i; alter index i2 rename to i; commit; \d t
create type e as enum ('a'); create type e2 as enum ('b'); begin; drop type e; alter type e2 rename to e; select 'b'::e; commit; select 'b'::e;
create type c as (a int); create type c2 as (b text); begin; drop type c; alter type c2 rename to c; select row('q')::c; commit; select row('q')::c;
create domain d as int; create domain d2 as text; begin; drop domain d; alter domain d2 rename to d; select 'q'::d; commit; select 'q'::d;
create function f() returns int language sql as 'select 1'; create function f2() returns int language sql as 'select 2'; begin; drop function f(); alter function f2() rename to f; select f(); commit; select f();
create schema os; create table os.t(a int); create table w(a int); begin; drop schema os cascade; alter schema sy rename to os; select * from os.w; rollback; select * from w; select * from os.t;
begin; drop table w; create table w(z text); insert into w values ('z'); alter table w rename to w9; create table w(y int); select * from w; select * from w9; commit; select * from w9;
begin; drop table t; alter table os.t set schema sy; select * from t; commit; \d t
create table q1(a int); create table q2(a int); insert into q1 values(1); insert into q2 values (2); begin; alter table q1 rename to q3; alter table q2 rename to q1; alter table q3 rename to q2; select * from q1; select * from q2; commit; select * from q1; select * from q2;
create materialized view m1 as select 1 as x; create materialized view m2 as select 2 as x; begin; drop materialized view m1; alter materialized view m2 rename to m1; select * from m1; commit; select * from m1; refresh materialized view m1;
create table pp(a int) partition by list (a); create table pp1 partition of pp for values in (1); create table n1(a int); insert into n1 values (1); begin; drop table pp1; alter table n1 rename to pp1; alter table pp attach partition pp1 for values in (1); select tableoid::regclass, * from pp; commit; select tableoid::regclass, * from pp;
savepoint x; begin; savepoint x; drop table q1; alter table q2 rename to q1; rollback to x; select * from q1; drop table q1; release x; alter table q2 rename to q1; commit; select * from q1; select * from q2;
create table k1(a int constraint kk check (a>0), constraint uk unique(a)); create table k2(a int unique); begin; drop table k1; alter table k2 rename constraint k2_a_key to uk; alter table k2 rename to k1; commit; \d k1
create role rr1; create role rr2; begin; drop role rr1; alter role rr2 rename to rr1; commit; drop role rr1;
drop schema os cascade; drop schema sy cascade;
create schema sy; set search_path=sy;
create table p(a int primary key, b text) partition by range (a); create table p1 partition of p for values from (0) to (10); insert into p values (1,'old');
create table p_new(a int primary key, b text) partition by range (a); create table p_new1 partition of p_new for values from (0) to (10); insert into p_new values (2,'new');
begin; drop table p; alter table p_new rename to p; alter table p_new1 rename to p1; alter index p_new_pkey rename to p_pkey; select tableoid::regclass, * from p; insert into p values (3,'x'); commit;
select tableoid::regclass, * from p; select * from p1; select conname, conrelid::regclass, conindid::regclass from pg_constraint where conrelid = 'p'::regclass order by 1; \d p
begin; drop table p; alter foreign table fp rename to p; select * from p; commit; select * from p; explain (verbose, costs off) select * from p;
create table par(a int primary key); create table ch(a int references par); create table par_new(a int primary key); insert into par_new values (1);
begin; drop table par cascade; alter table par_new rename to par; alter table ch add foreign key (a) references par; insert into ch values (1); commit; insert into ch values (2);
create table g(id int generated always as identity, t text default 'q'); create table g_new(id int generated always as identity (start 100), t text default 'n'); begin; drop table g; alter table g_new rename to g; alter sequence g_new_id_seq rename to g_id_seq; insert into g default values; commit; insert into g default values; select * from g; select pg_get_serial_sequence('g','id');
create table tr(a int); create table tr_new(a int); create function tf() returns trigger language plpgsql as 'begin raise notice ''%'', tg_table_name; return new; end'; create trigger x before insert on tr for each row execute function tf(); create trigger x before insert on tr_new for each row execute function tf();
begin; drop table tr; alter table tr_new rename to tr; insert into tr values (1); commit; insert into tr values (2); select tgrelid::regclass, tgname from pg_trigger where not tgisinternal;
create temp table z(a int); create table z(a int); begin; drop table pg_temp.z; alter table z rename to z9; commit; select * from z9;
prepare q as select * from tr; execute q; create table tr_b(a int); insert into tr_b values (9); begin; drop table tr; alter table tr_b rename to tr; execute q; commit; execute q;
create table n1(a int); create table n2(a int); begin; alter table n2 rename to n1; rollback; begin; drop table n1; savepoint s; create table n1(b int); savepoint s2; drop table n1; alter table n2 rename to n1; rollback to s; alter table n2 rename to n1; commit; \d n1
\d n2
\restart
set search_path=sy; select * from p; select * from tr; select * from g; select * from ch; insert into tr values (3); insert into ch values (5);
drop schema sy cascade;
create schema sy; set search_path=sy;
create table a1(a int); begin; savepoint s; create table n1(b int); savepoint s2; drop table n1; rollback to s; create table n1(c int); commit; \d n1
begin; savepoint s; create table n3(b int); drop table n3; rollback to s; create table n3(c int); commit; \d n3
begin; savepoint s; create table n4(b int); alter table n4 rename to n5; rollback to s; create table n4(c int); create table n5(a int); commit; \d n4
begin; savepoint s; create table m4(b int); savepoint s2; alter table m4 rename to m5; rollback to s2; select * from m4; rollback to s; create table m4(c int); create table m5(a int); commit; \d m4
begin; savepoint s; create view vv as select 1; savepoint s2; drop view vv; rollback to s; create view vv as select 2 as z; commit; select * from vv;
begin; savepoint s; create sequence q; savepoint s2; drop sequence q; rollback to s; create sequence q start 5; commit; select nextval('q');
begin; savepoint s; create index ii on a1(a); savepoint s2; drop index ii; rollback to s; create index ii on a1(abs(a)); commit; \d a1
begin; savepoint s; create type tt as enum('a'); savepoint s2; drop type tt; rollback to s; create type tt as enum('b'); commit; select 'b'::tt;
begin; savepoint s; create type cc as (a int); savepoint s2; drop type cc; rollback to s; create type cc as (a int); commit;
begin; savepoint s; create domain dd as int; savepoint s2; drop domain dd; rollback to s; create domain dd as int; commit;
begin; savepoint s; create function ff() returns int language sql as 'select 1'; savepoint s2; drop function ff(); rollback to s; create function ff() returns int language sql as 'select 2'; commit; select ff();
begin; savepoint s; create schema s9; savepoint s2; drop schema s9; rollback to s; create schema s9; commit; drop schema s9;
create table par(a int primary key); create table ch(a int references par); insert into ch values (5);
begin; insert into ch values (5); commit; begin; savepoint s; create table n7(b int); savepoint s2; drop table n7; rollback to s; create table n7(c int); commit; insert into ch values (5); insert into ch values (5);
drop schema sy cascade;
