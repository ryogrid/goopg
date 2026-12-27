-- COPY FROM STDIN into what takes no rows: the data is asked for, and is not run as statements
create schema cv; set search_path=cv; create table t (a int, b text); create view v as select * from t; create materialized view m as select * from t; create sequence s;
copy v from stdin;
1	x
select 'data, not a statement';
\.
select 1 as after;
copy m from stdin;
1	x
\.
copy s from stdin;
1	x
\.
copy v (nope) from stdin;
copy v from stdin (format nope);
copy v (a, a) from stdin;
copy pg_catalog.pg_tables from stdin;
drop table t cascade;
\.
begin; copy v from stdin;
1	x
\.
select 2; rollback;
select 3 \; copy v from stdin \; select 4;
1	x
\.
copy v from stdin csv;
1,x
\.
select * from t; copy t from stdin;
4	y
\.
select * from t;
copy v to stdout; copy s to stdout;
