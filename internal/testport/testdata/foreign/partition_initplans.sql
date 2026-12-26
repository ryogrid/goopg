-- An InitPlan of UPDATE and DELETE runs once, not again for the next partition, where
-- it would see the rows that were changed.
create extension postgres_fdw;
do $$ begin execute format('create server fpi_lb foreign data wrapper postgres_fdw options (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); end $$;
create user mapping for current_user server fpi_lb options (user 'postgres', password_required 'false');
create table fpi_r1 (id int, w int); create table fpi_r2 (id int, w int); insert into fpi_r1 values (1, 1), (2, 2); insert into fpi_r2 values (5, 5), (6, 6);
create table fpi_p (id int, w int) partition by range (id);
create foreign table fpi_p1 partition of fpi_p for values from (0) to (4) server fpi_lb options (table_name 'fpi_r1');
create foreign table fpi_p2 partition of fpi_p for values from (4) to (9) server fpi_lb options (table_name 'fpi_r2');
create function fpi_f() returns int volatile language plpgsql as $$ begin raise notice 'called'; return 1; end $$;
begin; update fpi_p t1 set w = (select sum(t2.w) from fpi_p t2) returning t1.*; rollback;
begin; update fpi_p t1 set w = (select sum(t2.w) from fpi_p t2) + t1.id returning t1.*; rollback;
begin; update fpi_p t1 set (id, w) = (select t1.id, sum(t2.w) from fpi_p t2 where t2.id < 0) returning t1.*; rollback;
begin; update fpi_p t1 set w = 0 where (select sum(t2.w) from fpi_p t2) = 14 returning t1.*; rollback;
begin; update fpi_p t1 set w = 0 where exists (select 1 from fpi_p t2 where t2.w > 0 offset 0) and w = any (array(select w from fpi_p)) returning t1.*; rollback;
begin; delete from fpi_p t1 where (select sum(t2.w) from fpi_p t2) = 14 returning t1.*; rollback;
begin; update fpi_p t1 set w = (select fpi_f()) returning t1.*; rollback;
