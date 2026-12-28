-- TOAST values that are gone, and what VACUUM makes of them
create function val(i int, n int) returns text language sql immutable as $$ select string_agg(md5((i * 1000 + g)::text), '') from generate_series(1, n / 32) g $$;
create table t (id int primary key, a text, b text);
alter table t alter a set storage external, alter b set storage external;
create function toast(rel regclass) returns text language sql stable as $$ select format('pg_toast.%I', relname) from pg_class where oid = (select reltoastrelid from pg_class where oid = rel) $$;
create function chunks(rel regclass, out vals bigint, out chunks bigint) language plpgsql as $$ begin execute 'select count(distinct chunk_id), count(*) from ' || toast(rel) into vals, chunks; end $$;
insert into t select i, val(i, 6400), val(-i, 3200) from generate_series(1, 20) i;
select * from chunks('t');
-- an update keeps the values that it does not change
update t set id = id + 100 where id <= 3;
select * from chunks('t');
update t set a = 'short' where id = 101;
select * from chunks('t');
update t set a = val(5, 6400) where id = 5;
select * from chunks('t');
update t set a = a || 'x' where id = 6;
select * from chunks('t');
update t set a = null, b = null where id = 7;
select * from chunks('t');
delete from t where id in (8, 9);
select * from chunks('t');
begin; delete from t where id = 10; update t set a = '' where id = 11; select * from chunks('t'); rollback;
select * from chunks('t');
begin; savepoint s; delete from t where id = 10; rollback to s; commit;
select * from chunks('t'); select id, length(a), length(b), md5(a) from t where id in (10, 11, 101, 5, 6) order by 1;
-- the same version twice in one transaction
begin; update t set a = val(12, 6464) where id = 12; update t set a = val(12, 6496) where id = 12; delete from t where id = 12; select * from chunks('t'); commit;
-- on conflict, merge
insert into t values (13, 'n', 'n') on conflict (id) do update set a = excluded.a;
select * from chunks('t');
insert into t values (14, val(1, 6400), 'n') on conflict (id) do nothing;
select * from chunks('t');
merge into t using (values (15), (16)) v(i) on id = i when matched and i = 15 then delete when matched then update set b = 'm';
select * from chunks('t');
-- the old snapshot has its values
begin isolation level repeatable read; select count(*) from t;
commit;
-- VACUUM
vacuum t;
select * from chunks('t');
select relpages, reltuples from pg_class where oid = (select reltoastrelid from pg_class where relname = 't');
insert into t select i, val(i, 6400), val(-i, 3200) from generate_series(21, 24) i;
select pg_relation_size(toast('t')::regclass);
delete from t where id > 10; vacuum t;
select pg_relation_size(toast('t')::regclass), pg_relation_size((select indexrelid from pg_index where indrelid = toast('t')::regclass)) > 8192;
select relpages, reltuples, relallvisible from pg_class where oid = toast('t')::regclass;
-- only one of the two
create table u (id int, a text);
alter table u alter a set storage external;
insert into u select i, val(i, 6400) from generate_series(1, 20) i;
delete from u;
vacuum (process_toast false) u;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
vacuum (process_main false) u;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
insert into u select i, val(i, 6400) from generate_series(1, 20) i;
delete from u;
vacuum (process_main false) u;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
insert into u select i, val(i, 6400) from generate_series(1, 20) i;
delete from u where id > 2;
select toast('u') as toast \gset
vacuum :toast;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
insert into u select i, val(i, 6400) from generate_series(1, 20) i;
delete from u where id between 3 and 18;
vacuum full u;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
select relpages, reltuples from pg_class where oid = toast('u')::regclass;
select id, length(a), md5(a) from u order by id;
delete from u where id = 1; create index ui on u (id); cluster u using ui;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
select relpages, reltuples from pg_class where oid = toast('u')::regclass;
truncate u;
select pg_relation_size('u'), pg_relation_size(toast('u')::regclass);
-- partitions: the row moves with its values
create table p (id int, a text) partition by range (id);
create table p1 partition of p for values from (0) to (10);
create table p2 partition of p for values from (10) to (20);
alter table p1 alter a set storage external; alter table p2 alter a set storage external;
insert into p select i, val(i, 6400) from generate_series(1, 3) i;
update p set id = id + 10 where id < 3;
select * from chunks('p1'); select * from chunks('p2');
-- options of the TOAST relation
create table o (a text) with (toast.vacuum_index_cleanup = off, toast.vacuum_truncate = off);
alter table o alter a set storage external;
insert into o select val(i, 6400) from generate_series(1, 5) i; delete from o; vacuum o;
select pg_relation_size('o'), pg_relation_size(toast('o')::regclass);
