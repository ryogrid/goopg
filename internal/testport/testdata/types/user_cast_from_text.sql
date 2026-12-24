-- A user's implicit cast from text concerns every text: the queries of psql and
-- pg_dump over the catalogs still work.
create type ct as (a text);
create function to_ct(text) returns ct language sql as 'select row($1)::ct';
create cast (text as ct) with function to_ct(text) as implicit;
create table dd (a int default 5, b text collate "C" not null);
create view dv as select a from dd;
create table de (a int);
create index di on de (a) where a > 0;
\d dd
\d+ dv
\d di
select pg_get_expr(indpred, indrelid) from pg_index where indexrelid = 'di'::regclass;
select a.attnum, (select pg_catalog.pg_get_expr(d.adbin, d.adrelid, true) from pg_catalog.pg_attrdef d
  where d.adrelid = a.attrelid and d.adnum = a.attnum and a.atthasdef) from pg_attribute a where a.attrelid = 'dd'::regclass and attnum > 0 order by 1;
select count(*) from pg_publication p join pg_publication_namespace n on p.oid = n.pnpubid;
select array_to_string(attoptions, ', ') from pg_attribute where attrelid = 'dd'::regclass and attnum = 1;
select 'a'::text = 1::oid;
select lower(b), abs(b) from dd;
-- The operand of CASE is computed once.
create sequence s;
create function vol(text) returns text language plpgsql as $$ begin perform nextval('s'); return $1; end $$;
select case vol('bar') when 'foo' then 1 when 'zoo' then 2 when 'bar' then 3 end, currval('s');
