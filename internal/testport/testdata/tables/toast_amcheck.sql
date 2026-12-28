-- amcheck of a TOAST relation, its index and the values in it
create extension amcheck;
create function val(i int, n int) returns text language sql immutable as $$ select string_agg(md5((i * 1000 + g)::text), '') from generate_series(1, n / 32) g $$;
create type e as enum ('a', 'b');
create table t (id int primary key, n numeric, e e, u uuid, i interval, nm name, c "char", a text, p point, b text, arr int[], ea e[]);
alter table t alter a set storage external;
insert into t select i, i * 1.5, 'b', gen_random_uuid(), '1 day', 'n' || i, 'x', val(i, 6400), '(1,2)', repeat(val(i, 640), 100), array(select g from generate_series(1, 2000) g), array['a', 'b']::e[] from generate_series(1, 30) i;
insert into t (id) select i from generate_series(31, 40) i;
select reltoastrelid as r from pg_class where oid = 't'::regclass \gset
select indexrelid as x from pg_index where indrelid = :r \gset
\set all 'select ''t'' as rel, * from verify_heapam(''t'', check_toast => true) union all select ''toast'', * from verify_heapam(:r) order by 1, 2, 3, 4, 5'
:all;
select bt_index_check(:x, true, true); select bt_index_parent_check(:x, true, true, true);
update t set a = a || 'x' where id < 10; delete from t where id between 10 and 15; update t set b = 'y' where id = 20;
:all;
select bt_index_check(:x, true, true);
begin; delete from t where id = 16; update t set a = val(3, 3200) where id = 17; :all; rollback;
:all;
vacuum t;
:all;
select bt_index_parent_check(:x, true, true, true);
vacuum full t; select reltoastrelid as r from pg_class where oid = 't'::regclass \gset
select indexrelid as x from pg_index where indrelid = :r \gset
:all; select bt_index_parent_check(:x, true, true, true);
