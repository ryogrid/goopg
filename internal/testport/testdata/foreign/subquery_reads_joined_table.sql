-- a condition with a correlated subquery on a table that is not the first of the join: its column is fetched
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(id int, k int, s text); insert into la values (1,0,'a'),(2,1,'b'),(3,1,null),(4,2,'c'),(5,null,'a'),(6,3,null); analyze la;
create table ld(k int, n int, s text); insert into ld values (1,1,'a'),(2,null,'b'),(3,3,'c'); analyze ld;
create foreign table a(id int, k int, s text) server lb options (table_name 'la', use_remote_estimate 'true');
create foreign table d(k int, n int, s text) server lb options (table_name 'ld', use_remote_estimate 'true');
select t3.k, t4.k from d t3 cross join a t4 where t4.k = (select count(*) from a t5 join a t6 on t5.id = t6.id where t4.id = t5.id) order by 1, 2;
select t3.k, t4.k from d t3 cross join a t4 where t4.k < (select max(t5.id) from a t5 where t5.id = t4.id) order by 1, 2;
select t3.k from d t3 cross join a t4 where not exists (select 1 from la t5 where t5.id = t4.id + 3 and t5.k is null offset 0) order by 1;
select t3.k from d t3 left join a t4 on t4.k = (select count(*) from la t5 where t5.id = t4.id) order by 1;
select t3.k, t4.k from ld t3 cross join a t4 where t4.k = (select count(*) from la t5 where t5.id = t4.id and (select count(*) from la t6 where t6.id = t4.id) = 1) order by 1, 2;
