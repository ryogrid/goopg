-- Types of users are told apart from each other and from text: bounds of partitions, merged columns, operators, transforms.
create type e1 as enum ('z','a'); create type e2 as enum ('a','z'); create type c1 as (x int, y text); create type c2 as (x int, y text);
-- E partition bound
create table pt (e e1) partition by list (e);
create table pt1 partition of pt for values in ('a'::e2);
create table pt2 partition of pt for values in ('a'::text);
create table pt3 partition of pt for values in ('z'::e1);
-- I add column
create table par (a int); create table chi (a int, b e1, c varchar(5), d c1) inherits (par);
alter table par add column b e2;
alter table par add column b text;
alter table par add column c varchar(9);
alter table par add column d c2;
alter table par add column b e1;
-- N collate
create table co1 (e e1 collate "C");
create table co2 (e c1 collate "C");
create index on chi (b collate "C");
select 'a'::e1 collate "C";
-- O overload
create function f(e1) returns text language sql as $$ select 'e1' $$;
create function f(e2) returns text language sql as $$ select 'e2' $$;
create function f(c1) returns text language sql as $$ select 'c1' $$;
create function f(c2) returns text language sql as $$ select 'c2' $$;
create function f(text) returns text language sql as $$ select 'text' $$;
select f('a'::e1), f('a'::e2), f(row(1,'b')::c1), f(row(1,'b')::c2), f('a'::text);
drop function f(e2); select proargtypes::regtype[] from pg_proc where proname='f' and pronamespace='ty'::regnamespace order by oid;
create or replace function f(e1) returns e2 language sql as $$ select 'a'::e2 $$;
create function sdef(p e1 default 'a', q c1 default row(1,'k')) returns text language sql as $$ select p::text $$;
select pg_get_function_arguments('sdef'::regproc); select sdef();
-- Q operator
create function oe(e1,e2) returns e1 language sql immutable as $$ select $1 $$;
create operator %% (leftarg=e1, rightarg=e2, function=oe);
select oprleft::regtype, oprright::regtype, oprresult::regtype from pg_operator where oprname='%%';
select pg_typeof('z'::e1 %% 'a'::e2);
-- S opclass
create operator class eoc for type e1 using btree as operator 1 <(e1,e1), operator 3 =(e1,e1), function 1 enum_cmp(e1,e1);
create operator class eoc2 for type e1 using btree as operator 1 <(anyenum,anyenum), function 1 enum_cmp(anyenum,anyenum);
-- T range
create type er as range (subtype = e1);
select 'z'::e1 < 'a'::e1 as lt, er('z','a'), er('z','a') @> 'z'::e1 as c;
select er('a','z');
create type cr as range (subtype = c1); select cr(row(1,'a')::c1, row(2,'a')::c1) @> row(1,'z')::c1;
select rngtypid::regtype, rngsubtype::regtype, rngcollation from pg_range where rngtypid in ('er'::regtype,'cr'::regtype) order by 1;
create table rt (r er, k cr); insert into rt values (er('z','a'), cr(row(1,'a')::c1, row(2,'a')::c1)); select * from rt where r && er('z','z','[]');
-- U stored expressions
create table se (e e1 default 'a'::e1, e_2 e2 default 'z', c c1 default row(1,'a')::c1, g text generated always as ('a'::text || 'b') stored, a e1[] default '{a}'::e1[], check (e <> 'z'::e1), check (c <> row(9,'q')::c1));
select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid='se'::regclass order by adnum;
select pg_get_constraintdef(oid) from pg_constraint where conrelid='se'::regclass order by 1;
insert into se default values; select * from se;
create index sei on se ((case when e='a'::e1 then 'z'::e1 else e end)); create index sei2 on se ((array[e, 'a'::e1])); create index sei3 on se (e_2) where e = 'a'::e1;
select pg_get_indexdef(i) from unnest(array['sei','sei2','sei3']::regclass[]) i; select indexrelid::regclass, indcollation from pg_index where indrelid='se'::regclass order by 1;
-- A order of index keys
create table ck (c c1, r er, e e1); insert into ck select row(i,'k')::c1, er('z','a'), (array['z','a']::e1[])[1+i%2] from generate_series(-5,300) i; create index on ck (c); create index on ck (e); analyze ck;
set enable_seqscan=off; select c from ck where c < row(2,'a')::c1 order by c; select count(*), min(c), max(c) from ck where c > row(9,'k')::c1; select e, count(*) from ck where e >= 'a' group by e; select count(*) from ck where e < 'a'; reset enable_seqscan;
-- M transform
create function tfrom(internal) returns internal language internal as 'int4out';
create function tto(internal) returns c2 language internal as 'int4in';
create transform for c1 language sql (to sql with function tto(internal));
