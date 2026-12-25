-- What a script of CREATE EXTENSION makes are members of the extension.
create extension hstore;
\dx+ hstore
create table h1 (h hstore);
create view v1 as select h -> 'a' as x, h::json from h1;
drop operator -> (hstore, text);
drop cast (hstore as json);
drop operator class btree_hstore_ops using btree;
drop extension hstore;
drop extension hstore cascade;
select count(*) from pg_operator where oid >= 16384;
select count(*) from pg_cast where oid >= 16384;
select count(*) from pg_opclass where oid >= 16384;
select count(*) from pg_opfamily where oid >= 16384;
select count(*) from pg_amop where oid >= 16384;
select count(*) from pg_amproc where oid >= 16384;
select count(*) from pg_proc where oid >= 16384;
\d h1
create schema x;
create extension hstore schema x;
select x.hstore('a', 'b') operator(x.->) 'a';
alter extension hstore set schema public;
select hstore('a', 'b') -> 'a';
drop schema x;
drop extension hstore;
