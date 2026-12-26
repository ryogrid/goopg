-- a UNION ALL with foreign tables that reads the row of another table is evaluated for each of its rows
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(id int, k int, s text); insert into la values (1,1,'a'),(2,2,'b'),(3,3,null),(4,4,'c'),(5,null,'a'),(6,3,null);
create table lb(id int, k int, s text); insert into lb values (1,0,'a'),(2,1,'b'),(3,1,null),(4,2,'c'),(4,5,'a'),(6,3,null);
analyze la; analyze lb;
create foreign table a(id int, k int, s text) server lb options (table_name 'la');
create foreign table b(id int, k int, s text) server lb options (table_name 'lb');
analyze a; analyze b;
begin;
delete from a t1 using (select t3.id as k, count(*) as m, max(t3.s) as u from b t3 group by 1) t2 where t1.id in (select t4.id from b t4 union all select t5.id from b t5 join b t6 on t5.id = t6.id where t5.s = t2.u) and t1.k = t2.k returning t1.*, t2.*;
rollback;
select t1.*, t2.* from a t1, (select t3.id as k, count(*) as m, max(t3.s) as u from b t3 group by 1) t2 where t1.id in (select t4.id from b t4 union all select t5.id from b t5 join b t6 on t5.id = t6.id where t5.s = t2.u) and t1.k = t2.k order by t1.id;
begin;
update a t1 set s = t2.u from (select t3.id as k, count(*) as m, max(t3.s) as u from b t3 group by 1) t2 where t1.id in (select t4.id from b t4 union all select t5.id from b t5 join b t6 on t5.id = t6.id where t5.s = t2.u) and t1.k = t2.k returning t1.*, t2.*;
rollback;
begin;
delete from la t1 using (select t3.id as k, count(*) as m, max(t3.s) as u from b t3 group by 1) t2 where t1.id in (select t4.id from b t4 union all select t5.id from b t5 join b t6 on t5.id = t6.id where t5.s = t2.u) and t1.k = t2.k returning t1.*, t2.*;
rollback;
begin;
delete from la t1 using (select t3.id as k, count(*) as m, max(t3.s) as u from lb t3 group by 1) t2 where t1.id in (select t4.id from lb t4 union all select t5.id from lb t5 join lb t6 on t5.id = t6.id where t5.s = t2.u) and t1.k = t2.k returning t1.*, t2.*;
rollback;
-- the row one level further out is not taken instead
select t0.id, (select string_agg(t2.id::text, ',' order by t2.id) from b t2 where t2.id in (select t4.id + 100 from b t4 union all select t5.id from b t5 join b t6 on t5.id = t6.id where t5.s = t2.s) and t0.id > 0) from a t0 order by 1;
select t2.id, t2.s, x.i from b t2, lateral (select t4.id from b t4 where t4.s = t2.s union all select t5.k from b t5 where t5.id = t2.id) x(i) order by 1, 2, 3;
select t2.id, t2.s, x.i from b t2 left join lateral (select t4.id from b t4 where t4.s = t2.s union all select t5.k from lb t5 where t5.id = t2.id) x(i) on x.i > 1 order by 1, 2, 3;
select t2.id, t2.s, x.i, t7.s from b t2, lateral (select t4.id from b t4 union all select t5.id from b t5 where t5.k <> t2.k) x(i), b t7 where t7.id = x.i and x.i > 2 order by 1, 2, 3, 4 limit 12;
select t2.id, x.i from lb t2, lateral (select t4.id from lb t4 union all select t5.id from lb t5 where t5.k <> t2.k) x(i) where x.i = t2.id order by 1, 2;
