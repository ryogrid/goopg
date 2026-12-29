-- The TOAST relation of a table and its index in the catalogs, and their files.
\set toast 'select c.relname::text as t, x.relkind, x.relnamespace::regnamespace::text ~ ''^pg_toast'' as nsp, x.relname = ''pg_toast_'' || c.oid as named, x.relam, x.relnatts, x.relhasindex, x.relpersistence, x.relreplident, x.reltype, x.relowner = c.relowner as owner, x.reltablespace = c.reltablespace as spc, x.reltoastrelid from pg_class c join pg_class x on x.oid = c.reltoastrelid where c.relname ~ ''^tr_'' order by 1'
\set files 'select c.relname::text as t, pg_relation_size(c.reltoastrelid) as toast, pg_relation_size(i.indexrelid) > 0 as index, pg_table_size(c.oid) >= pg_relation_size(c.oid) + pg_relation_size(c.reltoastrelid) + pg_relation_size(i.indexrelid) as in_table from pg_class c join pg_index i on i.indrelid = c.reltoastrelid where c.relname ~ ''^tr_'' order by 1'
create table tr_a (id int primary key, v text);
create table tr_int (id int, n int8);
create table tr_short (id int, v varchar(10));
create table tr_vc (id int, v varchar(600));
create table tr_num (n numeric);
create table tr_arr (n int[]);
create table tr_part (id int, v text) partition by range (id);
create table tr_part1 partition of tr_part for values from (1) to (10);
create unlogged table tr_unl (id int, v text);
create temp table tr_tmp (id int, v text);
create materialized view tr_mv as select 1 as id, 'x'::text as v;
create view tr_view as select * from tr_a;
:toast;
select relname, reltoastrelid from pg_class where relname ~ '^tr_' and reltoastrelid = 0 order by 1;
select c.relname::text as t, i.relkind, i.relname = 'pg_toast_' || c.oid || '_index' as named, i.relam, i.relnatts, i.relpersistence, i.relnamespace::regnamespace::text ~ '^pg_toast' as nsp, x.indnatts, x.indnkeyatts, x.indisunique, x.indisprimary, x.indisvalid, x.indisready, x.indkey, x.indcollation, x.indclass, x.indoption
  from pg_class c join pg_index x on x.indrelid = c.reltoastrelid join pg_class i on i.oid = x.indexrelid where c.relname ~ '^tr_' order by 1;
select a.attname, a.atttypid::regtype, a.attnum, a.attlen, a.attstorage, a.attnotnull, a.attalign, a.attcompression, a.attstattarget
  from pg_class c join pg_attribute a on a.attrelid = c.reltoastrelid where c.relname = 'tr_a' order by attnum;
select a.attname, a.atttypid::regtype, a.attnum, a.attlen, a.attstorage, a.attnotnull
  from pg_class c join pg_index x on x.indrelid = c.reltoastrelid join pg_attribute a on a.attrelid = x.indexrelid where c.relname = 'tr_a' order by attnum;
:files;

select pg_indexes_size(reltoastrelid) > 0 as index, pg_total_relation_size(reltoastrelid) = pg_indexes_size(reltoastrelid) as total from pg_class where relname = 'tr_vc';

-- a column that needs it makes it
begin;
alter table tr_int add column v text;
select reltoastrelid <> 0 from pg_class where relname = 'tr_int';
rollback;
select reltoastrelid <> 0 from pg_class where relname = 'tr_int';
alter table tr_int add column v text;
alter table tr_short alter column v type text;
insert into tr_int select 1, 1, string_agg(md5(i::text), '') from generate_series(1, 1000) i;
select length(v), md5(v) from tr_int;
select reltoastrelid <> 0 from pg_class where relname = 'tr_short';
alter table tr_int drop column v;
select reltoastrelid <> 0 from pg_class where relname = 'tr_int';

-- the relation keeps its number when the files change
alter table tr_a alter column v set storage external;
insert into tr_a select g, repeat(chr(64 + g), 5000 * g) from generate_series(1, 20) g;
:files;
create temp table tr_was as select c.relname, c.reltoastrelid as rel, i.indexrelid as index, x.relfilenode as relfile, y.relfilenode as indexfile
  from pg_class c join pg_index i on i.indrelid = c.reltoastrelid join pg_class x on x.oid = c.reltoastrelid join pg_class y on y.oid = i.indexrelid where c.relname ~ '^tr_';
\set changed 'select c.relname::text as t, c.reltoastrelid = w.rel as rel, i.indexrelid = w.index as index, x.relfilenode = w.relfile as relfile, y.relfilenode = w.indexfile as indexfile from tr_was w join pg_class c on c.relname = w.relname join pg_index i on i.indrelid = c.reltoastrelid join pg_class x on x.oid = c.reltoastrelid join pg_class y on y.oid = i.indexrelid where c.relname = ''tr_a'''
:changed;
begin;
truncate tr_a;
:changed;
select count(*) from tr_a;
rollback;
:changed;
select count(*), sum(length(v)) from tr_a;
reindex table tr_a;
:changed;
select count(*), sum(length(v)) from tr_a where v ~ '^[A-T]*$';
vacuum full tr_a;
:changed;
select id, length(v), left(v, 1) as f, right(v, 1) as l from tr_a order by id desc limit 3;
delete from tr_a where id > 2;
cluster tr_a using tr_a_pkey;
:changed;
drop view tr_view;
alter table tr_a alter column id type int8;
select id, length(v), v = repeat(chr(64 + id::int), 5000 * id::int) as eq from tr_a order by id;
truncate tr_a;
:files;
insert into tr_a values (1, repeat('z', 9000));
select id, length(v), v = repeat('z', 9000) from tr_a;

-- unlogged tables
insert into tr_unl select 1, string_agg(md5(i::text), '') from generate_series(1, 1000) i;
select length(v), md5(v) from tr_unl;

-- temporary tables
insert into tr_tmp select 1, string_agg(md5(i::text), '') from generate_series(1, 1000) i;
select length(v), md5(v) from tr_tmp;
truncate tr_tmp;
insert into tr_tmp select 2, string_agg(md5(i::text), '') from generate_series(1, 2000) i;
select length(v), md5(v) from tr_tmp;

-- nothing is left behind
select c.reltoastrelid as rel, i.indexrelid as index from pg_class c join pg_index i on i.indrelid = c.reltoastrelid where c.relname = 'tr_a' \gset
drop table tr_a;
select count(*) from pg_class where oid in (:rel, :index);
select count(*) from pg_attribute where attrelid in (:rel, :index);
select count(*) from pg_index where indexrelid = :index;
select count(*) from pg_depend where objid in (:rel, :index) or refobjid in (:rel, :index);
begin;
create table tr_back (v text);
insert into tr_back select string_agg(md5(i::text), '') from generate_series(1, 1000) i;
select length(v), md5(v) from tr_back;
select c.reltoastrelid as rel, i.indexrelid as index from pg_class c join pg_index i on i.indrelid = c.reltoastrelid where c.relname = 'tr_back' \gset
rollback;
select count(*) from pg_class where oid in (:rel, :index);
