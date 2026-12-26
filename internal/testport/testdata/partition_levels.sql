-- Foreign partitions on two levels, whose columns have another order.
\set VERBOSITY default
set client_min_messages=warning;
create extension postgres_fdw;
select format('create server s foreign data wrapper postgres_fdw options (host ''127.0.0.1'', port %L, dbname %L)', :'PORT', current_database()) \gexec
create user mapping for current_user server s options (user 'postgres');
create table r_e1(d int, v text, k text); create table r_e2(v text, k text, d int); create table r_u1(k text, d int, v text); create table r_def(k text, d int, v text);
create table m(k text not null, d int, v text default 'dv') partition by list (k);
create table m_e partition of m for values in ('e') partition by range (d);
create foreign table m_e1 partition of m_e for values from (0) to (10) server s options (table_name 'r_e1');
create foreign table m_e2(v text, k text not null, d int) server s options (table_name 'r_e2'); alter table m_e attach partition m_e2 for values from (10) to (20);
create table m_u(v text, d int, k text not null) partition by hash (d); alter table m attach partition m_u for values in ('u', 'w');
create foreign table m_u1 partition of m_u for values with (modulus 2, remainder 0) server s options (table_name 'r_u1'); create table m_u2 partition of m_u for values with (modulus 2, remainder 1);
create foreign table m_def partition of m default server s options (table_name 'r_def');
insert into m values ('e', 1, 'a'), ('e', 11, 'b'), ('u', 1, 'c'), ('u', 2, 'd'), ('u', 3, 'e'), ('zz', 1, 'f'), ('e', 2, 'g') returning tableoid::regclass, *;
insert into m values ('e', 21, 'none'); insert into m_e values ('u', 1, 'x'); insert into m_e(d, k) values (3, 'e'); insert into m_u(k, d) values ('w', 7);
copy m from stdin;
e	4	ca
e	14	cb
w	5	cc
q	1	cd
u	8	ce
\.
copy m_e (v, d, k) from stdin;
cf	5	e
cg	15	e
ch	16	u
\.
select tableoid::regclass, * from m order by k, d, v; select * from r_e2 order by d; select * from r_def;
update m set d = 12 where k = 'e' and d = 1 returning tableoid::regclass, *; update m set k = 'e', d = 13 where k = 'zz'; update m set v = v || '+' where k in ('e','w') returning tableoid::regclass, *;
update m set k = 'u' where v = 'c'; update m_u2 set k = 'e', d = 6 where d = 5; update m set d = d + 10 where k = 'e' and d = 2;
select tableoid::regclass, * from m order by k, d, v;
explain (verbose, costs off) select * from m where k = 'e' and d = 14; explain (verbose, costs off) select count(*) from m where k = 'e'; explain (verbose, costs off) select * from m where k = 'u' and d = 8; explain (costs off) select * from m where d = 2; explain (costs off) select * from m where k = 'q';
explain (verbose, costs off) delete from m where k = 'e' and d > 11; delete from m where k = 'e' and d > 11 returning tableoid::regclass, *;
create unique index on m(k, d); alter table m add primary key (k, d);
alter table m detach partition m_e; select count(*) from m; insert into m values ('e', 1, 'to default'); alter table m attach partition m_e for values in ('e'); delete from m where v = 'to default'; alter table m attach partition m_e for values in ('e'); select tableoid::regclass, count(*) from m group by 1 order by 1;
create trigger tg after insert or update or delete on m for each row execute function suppress_redundant_updates_trigger(); 
create index on m(d);
truncate m; select count(*) from m; drop table m; select count(*) from r_e1;
insert into r_e1 values (1,'x','e'); create table s2(k int, v text) partition by hash(k); create foreign table s2a partition of s2 for values with (modulus 1, remainder 0) server s options (table_name 'nosuch'); insert into s2 values (1,'a'); select * from s2;
