-- The triggers of a data-modifying WITH query see the rows that the main query
-- inserted into foreign tables so far, also those that wait for their batch.
SET client_min_messages = notice;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table l(a text, b int); create table base(a text, b int);
create foreign table f(a text, b int) server lb options (table_name 'base', batch_size '2');
create table p(a text, b int) partition by list (a);
create foreign table pf partition of p for values in ('A', 'B', 'C', 'D', 'E') server lb options (table_name 'base', batch_size '2');
create function rows() returns trigger language plpgsql as $$ begin raise notice '% rows', (select count(*) from f); return coalesce(new, old); end $$;
create trigger t before insert or update or delete on l for each row execute function rows();
with t as (insert into l values ('A', 1), ('B', 2), ('C', 3), ('D', 4), ('E', 5) returning *) insert into f select * from t;
truncate base;
with t as (update l set b = b + 100 returning *) insert into f select * from t where a < 'E';
truncate base;
with t as (update l set b = b + 100 returning *) insert into p select * from t where a < 'E';
truncate base;
with t as (merge into l using (values ('A', 1), ('E', 2)) v(a, b) on l.a = v.a when matched then update set b = v.b returning l.*) insert into f select * from t;
truncate base;
-- an error leaves no row that waits
with t as (update l set b = 1 / (b - 2) returning *) insert into f select * from t;
insert into l values ('F', 0);
with t as (delete from l returning *) insert into p select * from t where a < 'F';
select * from f order by a;
