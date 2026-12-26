-- The names in the query of a view mean what they meant at CREATE.
create schema sn1; create schema sn2; create schema sn3;
create table sn1.t (a int, b int); insert into sn1.t values (1, 10), (2, 20);
create table sn2.t (a int, b int); insert into sn2.t values (100, 1000);
create table sn1.u (a int, c text); insert into sn1.u values (1, 'one'), (3, 'three');
create function sn1.f(int) returns int language sql as 'select $1 + 1';
create function sn2.f(int) returns int language sql as 'select $1 + 1000';
create sequence sn1.sq;
set search_path = sn1, public;
create view v1 as select * from t;
create view v2 as select t.*, u.c from t join u on t.a = u.a;
create view v3 as select * from t natural left join u;
create view v4 as select x.a, f(x.b) as fb from t x where exists (select 1 from u where u.a = x.a);
create view v5 as select a, (select max(b) from t i where i.a <= o.a) as m from t o order by a desc;
create view v6 as with w as (select * from t) select * from w union all select a, a from u;
create view v7 as select sn1.t.a, sn1.t.b from sn1.t;
create view v8 (p, q) as select * from t;
create view v9 as select count(*) as n, sum(b) as s from t group by a having count(*) > 0 order by s;
create view v10 as select b from t where a = 1;
create view v11 as select y.p from t y (p, q);
create view v12 as select nextval('sq') > 0 as pos, 't'::regclass as r, 'sn1.u'::regclass::oid = 'u'::regclass::oid as same;
create view v13 as select t, row(t.*) as r from t;
create view v14 as select * from (select * from t) s, lateral (select s.b + 1 as b1) l;
create view v15 as select * from v2;
create materialized view m1 as select * from t where a > 0;
create view v16 as select * from t join u using (a) where c like 'o%';
create view v17 as select sn2.t.a as a2, t1.* from sn2.t, sn1.t t1;
-- another search_path, and objects of the same names in front
set search_path = sn2;
select * from sn1.v1; select * from sn1.v4; select * from sn1.v7; select * from sn1.v12; refresh materialized view sn1.m1; select * from sn1.m1;
set search_path = sn1, public;
create function pg_temp.f(int) returns int language sql as 'select -1';
create temp table t (z int); insert into pg_temp.t values (5);
select * from v1; select * from v2; select * from v4; select * from v10;
drop table pg_temp.t;
-- columns that come later are not seen, and take nothing
alter table u add column b int default 7; alter table t add column c text default 'new'; alter table t add d int;
select * from v1; select * from v2; select * from v3; select * from v4; select * from v5; select * from v6; select * from v8;
select * from v10; select * from v11; select * from v13; select * from v14; select * from v15; select * from v16; select * from v17;
select pg_get_viewdef('v1'::regclass);
\restart
set search_path = sn1, public;
select * from v1; select * from v2; select * from v3; select * from v4; select * from v5; select * from v6; select * from v8;
select * from v10; select * from v11; select * from v13; select * from v14; select * from v15; select * from v16; select * from v17;
-- renames
alter table t rename column a to aa; alter table t rename column d to a;
alter table t rename to t_new; alter table u rename to t; alter function f(int) rename to g;
alter sequence sq rename to sq_new; alter schema sn1 rename to sn4; set search_path = sn4, public;
select * from v1; select * from v2; select * from v3; select * from v4; select * from v5; select * from v6; select * from v8; select * from v9;
select * from v10; select * from v11; select * from v12; select * from v14; select * from v15; select * from v16; select * from v17;
refresh materialized view m1; select * from m1;
select pg_get_viewdef('v1'::regclass); select pg_get_viewdef('v10'::regclass); select pg_get_viewdef('m1'::regclass);
update v1 set b = 11 where a = 1; select * from t_new; insert into v10 values (99);
alter table t_new set schema sn3; alter function g(int) set schema sn3;
select * from v1; select * from v4; select pg_get_viewdef('v1'::regclass);
\restart
set search_path = sn4, public;
select * from v1; select * from v2; select * from v3; select * from v4; select * from v5; select * from v6; select * from v8;
select * from v10; select * from v11; select * from v12; select * from v14; select * from v15; select * from v16; select * from v17;
select pg_get_viewdef('v1'::regclass);
-- a rename that is rolled back
begin; alter table sn3.t_new rename column b to bb; select * from v1; select * from v5; rollback;
select * from v1; select * from v5;
begin; alter table sn3.t_new add column e int; select * from v1; rollback; select * from v1;
-- a column that no view uses can go
alter table sn3.t_new drop column c;
select * from v1; select * from v2; select * from v5; select * from v6; select * from v10;
\restart
set search_path = sn4, public;
select * from v1; select * from v2; select * from v5; select * from v6; select * from v10; select * from v11;
-- a view over a view that gains a column
create or replace view v1 as select aa as a, b, 5 as c from sn3.t_new;
create view o1 as select * from v1; create or replace view v1 as select aa as a, b, 5 as c, 6 as d from sn3.t_new;
select * from o1;
alter view v1 rename column b to bee; select * from o1;
-- the relations stay while a view needs them
drop table sn3.t_new; drop function sn3.g(int); drop table t; drop view v2; drop view v1;
create view free as select 1 as t;
drop table sn2.t;
set client_min_messages = warning;
drop schema sn4 cascade; drop schema sn3 cascade; drop schema sn2 cascade;
