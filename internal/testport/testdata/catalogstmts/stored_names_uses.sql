-- What a view, a policy or a trigger needs of a table, and copies of a database.
create function f(int) returns int language sql immutable as 'select $1 + 1';
create table t (a int, b int, c text, d int);
create view v1 as select a, f(b) as fb from t; create view v2 as select * from v1; create view v3 as select c from t where d > 0;
create materialized view m1 as select b, count(*) as n from t group by b;
create policy p on t using (d > 0 and exists (select 1 from v1 where v1.a = 5));
alter table t alter column a type bigint; alter table t alter column c type varchar(10); alter table t alter column b type bigint;
alter table t alter column d type bigint;
alter table t drop column a; alter table t drop column d;
alter table t drop column d cascade; select * from v3; select polname from pg_policy;
alter table t drop column b cascade; select relname from pg_class where relname in ('v1', 'v2', 'v3', 'm1') order by 1;
alter table t alter column c type varchar(10);
\restart
select * from v3; \d t
drop table t cascade;
-- sources of defaults and views in a copied database
create sequence sq; create table t (a int default nextval('sq'), b int default f(10), check (f(a) > 0));
create view v1 as select a, f(b) as fb from t; create view v2 as select v1.*, 's' || fb as s from v1; create materialized view m1 as select * from v2;
create function g(x int default f(1)) returns int language sql as 'select $1';
insert into t default values;
create database sn_copy template postgres;
\c sn_copy
insert into t default values; select * from t; select * from v2; refresh materialized view m1; select * from m1; select g();
alter function f(int) rename to f2; alter view v1 rename to v1n; insert into t default values; select * from v2; select pg_get_viewdef('m1'::regclass);
\c postgres
select * from v2; insert into t default values; select * from t;
\restart
\c sn_copy
insert into t (a) values (9); select * from v2; select g();
\c postgres
select * from v2;
drop database sn_copy; drop table t cascade; drop function g(int); drop function f(int); drop sequence sq;
