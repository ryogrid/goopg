-- TOAST relations in a database other than postgres.
\set QUIET 1
create database toast_other;
\c toast_other
\set QUIET 0
create function noise(seed int, n int) returns text language sql immutable as
  $$ select string_agg(md5(seed::text || '/' || i::text), '' order by i) from generate_series(1, n) i $$;
create table t (id int primary key, v text);
insert into t select i, noise(i, 200) from generate_series(1, 20) i;
select 't'::regclass::oid as t, 'pg_toast.pg_toast_' || 't'::regclass::oid as toast \gset
select count(*), count(distinct chunk_id), min(chunk_seq), max(chunk_seq) from :toast;
update t set v = noise(id + 50, 150) where id <= 10;
delete from t where id > 15;
vacuum t;
select count(*), count(distinct chunk_id) from :toast;
reindex table :toast;
reindex table concurrently :toast;
select format('reindex index concurrently %s_index', :'toast') as cmd \gset
:cmd;
vacuum (full) t;
cluster t using t_pkey;
truncate t;
insert into t select i, noise(i, 200) from generate_series(1, 3) i;
select 'pg_toast.pg_toast_' || 't'::regclass::oid as toast \gset
select count(*), sum(length(v)), md5(string_agg(v, '' order by id)) from t;
drop table t;
select count(*) from pg_class where relname = 'pg_toast_' || :t;
