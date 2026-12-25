create table tp(id int, a int, s text); insert into tp select g, g%4, g from generate_series(1,30) g;
select id from tp where '!~~*'::regoper is null;
select 'nosuch'::regclass from tp where false;
explain select 'nosuch'::regproc;
select 'abs'::regproc, 'abs(int4)'::regprocedure, 'nosuch(int4)'::regprocedure;
select 'nosuch'::regtype;
select s::regclass from tp where false;
create view vq as select 'nosuch'::regclass;
create view vq as select 'pg_class'::regclass c, 'int4'::regtype, '+(int4,int4)'::regoperator;
select * from vq;
alter table tp alter column a set (n_distinct = -0.25); analyze tp;
select attname, n_distinct from pg_stats where tablename = 'tp' order by 1;
alter table tp alter column a set (n_distinct = -0.05), alter column id set (n_distinct = 7); analyze tp;
select attname, n_distinct from pg_stats where tablename = 'tp' order by 1;
create role anna; set role anna;
\set VERBOSITY verbose
analyze tp; vacuum tp;
reset role;
\set VERBOSITY default
drop view vq; drop table tp; drop role anna;
