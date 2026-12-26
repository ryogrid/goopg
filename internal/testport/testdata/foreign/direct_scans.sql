-- A foreign table is changed on its server although the plan of another query of the
-- statement is copied to take out a Subquery Scan or to push a run condition down.
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table rb1 (id int, k int, w int); create table rb2 (id int, k int, w int);
create table a (id int, k int); create table d (k int, s text);
insert into a select i, i % 3 from generate_series(1, 9) i;
create table b (id int, k int, w int) partition by list (k);
create foreign table b1 partition of b for values in (0) server lb options (table_name 'rb1');
create foreign table b2 partition of b for values in (1, 2) server lb options (table_name 'rb2');
insert into b select i, i % 3, i from generate_series(1, 9) i;
create view vd as select distinct k, s from d;
begin;
with w1 as (select a.k, max(vd.s) as s from a left join vd on a.k = vd.k group by 1),
     w2 as (update b set w = -id returning id)
  select (select count(*) from w1), count(*) from w2;
select * from b order by id;
rollback;
with w1 as (delete from a using (select a.id, max(vd.s) as s from a left join vd on a.k = vd.k group by 1) x where a.id = x.id and a.id > 7 returning a.id),
     w2 as (update b set w = -id where id > 7 returning id, w)
  select * from w2 order by 1;
with w2 as (delete from b where id < 5 returning id, k)
  select w2.id, x.n from w2 join (select k, row_number() over (order by id) as n from a) x on x.n = w2.id where x.n <= 2 order by 1;
select * from b order by id;
select * from a order by id;
