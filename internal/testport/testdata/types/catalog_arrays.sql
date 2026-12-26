-- text[] columns of catalogs, and ORDER BY with a pattern operator
create table dd(a int); alter table dd alter a set (n_distinct = 5, n_distinct_inherited = 3);
select array_to_string(attoptions, ', '), pg_typeof(attoptions), attoptions[1] from pg_attribute where attrelid = 'dd'::regclass and attnum = 1;
select enumvals, pg_typeof(enumvals) from pg_settings where name = 'wal_level';
select array_agg(x order by x using ~<~), array_agg(x order by x using ~>~) from (values ('b'), ('a'), ('C')) v(x);
select x from (values ('b'), ('a'), ('C')) v(x) order by x using ~>~;
prepare q as select $1::int, 'a'::text; select parameter_types, pg_typeof(result_types) from pg_prepared_statements;
alter table dd alter a set (n_distinct = 6);
select attoptions from pg_attribute where attrelid = 'dd'::regclass and attnum = 1;
alter table dd alter a reset (n_distinct);
select attoptions from pg_attribute where attrelid = 'dd'::regclass and attnum = 1;
create extension postgres_fdw;
create server s foreign data wrapper postgres_fdw;
create foreign table ft (a int options (column_name 'x "y", \{z'), b int) server s;
select attname, attfdwoptions, attfdwoptions[1] from pg_attribute where attrelid = 'ft'::regclass and attnum > 0 order by attnum;
select * from pg_options_to_table((select attfdwoptions from pg_attribute where attrelid = 'ft'::regclass and attnum = 1));
