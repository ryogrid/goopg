-- a condition of the query that is checked in a LATERAL subquery reads columns of a pushed-down join
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(id int, k int, v int); insert into la values (1,0,1),(2,1,null),(3,1,2),(4,2,2),(5,null,3),(6,3,null),(7,3,3),(8,4,0); analyze la;
create foreign table a(id int, k int, v int) server lb options (table_name 'la', use_remote_estimate 'true');
create table lb(id int, k int, w int); insert into lb values (1,1,4),(2,1,4),(3,2,null),(4,null,1),(5,4,0),(6,5,2),(7,2,3); analyze lb;
create foreign table b(id int, k int, w int) server lb options (table_name 'lb', use_remote_estimate 'true');
create table ld(k int, n int); insert into ld values (1,1),(1,1),(2,null),(null,2),(3,3),(3,0); analyze ld;
create foreign table d(k int, n int) server lb options (table_name 'ld', use_remote_estimate 'true');
create view vj as select a.id, b.k as bk, b.w from a left join b on a.k = b.k;
select t1.id from vj t1 left join a t3 on t1.id = t3.id + 100, lateral (select t5.k as k2 from d t5 join a t6 on t5.k = t6.id and t5.k = t1.id) t4 where (t3.id + t4.k2) is distinct from t1.bk order by 1;
select t1.id, t4.k2 from vj t1, lateral (select t5.k as k2 from d t5 join a t6 on t5.k = t6.id and t5.k = t1.id) t4 where t4.k2 <> t1.bk + 5 order by 1, 2;
select t1.id from vj t1, lateral (select t5.k as k2 from d t5 join a t6 on t5.k = t6.id and t5.k = t1.id) t4 where t4.k2 <> t1.bk + 5 and t1.w is distinct from t4.k2 order by 1;
select t1.id from (select a.id, b.k as bk from a left join b on a.k = b.k) t1, lateral (select t5.k as k2 from d t5 join a t6 on t5.k = t6.id and t5.k = t1.id) t4 where t4.k2 <> t1.bk + 5 order by 1;
select t1.id from vj t1, lateral (select t5.k as k2 from d t5 where t5.k = t1.id) t4 where t4.k2 <> t1.bk + 5 order by 1;
select t1.id from vj t1 left join lateral (select t5.k as k2 from d t5 join a t6 on t5.k = t6.id and t5.k = t1.id) t4 on t4.k2 <> t1.bk + 5 order by 1;
