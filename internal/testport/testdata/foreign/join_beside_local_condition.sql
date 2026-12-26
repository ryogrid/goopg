-- Two tables of a server are joined there, and a third one is not, for it has a
-- condition that only this server can check. The join has to fetch what the
-- select list reads, and to keep the order that the plan relies on.
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN EXECUTE format('CREATE SERVER lo FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname %L, host %L, port %L)', current_database(), '127.0.0.1', current_setting('port')); END $$;
CREATE USER MAPPING FOR CURRENT_USER SERVER lo OPTIONS (user 'postgres', password_required 'false');
create table b (id int primary key, k int, v int, s text);
insert into b select g, g % 3, 9 - g, 's' || g from generate_series(1, 8) g;
analyze b;
create foreign table a (id int, k int, v int, s text) server lo options (table_name 'b');
create function lf(text) returns bool language plpgsql immutable as 'begin return $1 <> ''s3''; end';
select t2.k, t2.s from a t2 join a t1 on t1.id = t2.v join a t3 on t2.id = t3.id and lf(t3.s) order by t2.id;
select t2.k, t2.v + 1 from a t2 left join a t1 on t1.id = t2.v left join a t3 on t2.id = t3.id and lf(t3.s) order by t2.id;
select t1.s, t2.k, t3.id from a t1 right join a t2 on t1.id = t2.v left join a t3 on t1.id = t3.id and lf(t3.s) order by t2.v, t2.id;
select t2.k, sum(t2.v) from a t2 join a t1 on t1.id = t2.v join a t3 on t2.id = t3.id and lf(t3.s) group by t2.k order by t2.k;
select x.k, x.s from (select t2.* from a t2 join a t1 on t1.id = t2.v order by t2.s desc) x left join a t3 on x.id = t3.id and lf(t3.s) order by x.s desc;
alter server lo options (use_remote_estimate 'true');
select t2.k, t2.s from a t2 join a t1 on t1.id = t2.v join a t3 on t2.id = t3.id and lf(t3.s) order by t2.id;
select t1.s, t2.k, t3.id from a t1 right join a t2 on t1.id = t2.v left join a t3 on t1.id = t3.id and lf(t3.s) order by t2.v, t2.id;
