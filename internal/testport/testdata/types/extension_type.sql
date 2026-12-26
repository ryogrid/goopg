-- hstore, the type of an extension: with and without its schema, in public and in
-- another schema, before and after ALTER EXTENSION ... SET SCHEMA.
\set VERBOSITY default
create table before (b hstore);
create table before (b public.hstore);
create schema x;
create schema "Y y";
create extension hstore with schema public;
\dT+ hstore
\dx+ nosuch
create table t (a int primary key, b public.hstore, c hstore, d public.hstore[], e hstore[],
  f public.hstore not null);
create domain dom as public.hstore check (value is not null);
create domain doma as hstore[];
create type comp as (h public.hstore, n int);
create table u (d dom, a doma, c comp);
\d t
\d comp
insert into t values (1, 'b=>2, a=>1', '"x y"=>NULL', '{"a=>1","b=>2"}', null, 'k=>v');
insert into t values (2, 'b=>', null, null, null, '');
insert into t values (3, '', 'a=>1,a=>2', '{}', null, 'k=>v');
insert into u values ('a=>1', '{"b=>1"}', '("""c""=>""1""",2)');
insert into u values (null);
select * from t order by a;
select * from u;
select 'a=>1'::public.hstore, 'a=>1'::hstore, cast('b=>1' as public.hstore), '{"a=>1"}'::public.hstore[], 'c=>1'::dom;
select public.hstore 'a=>1', hstore 'b=>2', pg_typeof(b), pg_typeof(d) from t where a = 1;
select 'a=>1'::x.hstore;
select 'a=>1'::text::hstore, (b)::text from t where a = 1;
create function f(public.hstore) returns hstore language sql as 'select $1';
create function g(v hstore, public.hstore[]) returns public.hstore language plpgsql as 'declare r public.hstore := v; s hstore; begin s := r; return s; end';
select f('b=>1,a=>1'), g('z=>1', null), pg_typeof(f(''));
\df f
\df g
prepare p(public.hstore) as select $1, pg_typeof($1);
execute p('q=>1');
select atttypid::regtype, attlen, attalign, attstorage from pg_attribute where attrelid = 't'::regclass and attnum > 0 order by attnum;
select typname, typnamespace::regnamespace, typlen, typtype, typcategory, typinput, typoutput, typreceive, typsend, typelem::regtype from pg_type where typname like '%hstore' and typname not like '%ghstore' order by 1;
select hstore_in('b=>1,a=>1'), hstore_send('a=>1,b=>NULL');
select pg_describe_object(classid, objid, objsubid), deptype from pg_depend where refclassid = 'pg_extension'::regclass
  and refobjid = (select oid from pg_extension where extname = 'hstore') and classid = 'pg_type'::regclass and pg_describe_object(classid, objid, objsubid) not like '%ghstore%' order by 1;
drop type hstore;
drop function hstore_in(cstring);
alter table t add g public.hstore, alter c type public.hstore using c;
select g from t where a = 1;
create table cp (like t);
create table ctas as select b, d from t;
\d ctas
create view v as select b, 'a=>1'::hstore as c from t;
select * from v where b is not null order by b::text;
copy (select b, d from t order by a) to stdout;
alter extension hstore set schema x;
\d t
select f('b=>1');

select 'a=>1'::public.hstore;
select 'a=>1'::x.hstore, '{"a=>1"}'::x.hstore[];
create table t2 (b hstore);
create table t2 (b x.hstore, c x.hstore[]);
insert into t2 values ('a=>1', '{"b=>1"}');
insert into t (a, b, f) values (4, 'n=>4', '');
select * from t2;
select b, pg_typeof(b) from t where a = 4;
select b, c, pg_typeof(c) from v where b is not null order by b::text;
set search_path = x, public;
create table t3 (b hstore, c x.hstore);
\d t3
reset search_path;
drop extension hstore;
drop extension hstore cascade;
\d t
create table after (b hstore);
create extension hstore schema "Y y";
create table after (b "Y y".hstore, c "Y y".hstore[]);
insert into after values ('a=>1', '{"b=>1"}');
\d after
select * from after;
drop extension hstore cascade;
