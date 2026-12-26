-- CREATE TYPE AS RANGE: options, constructors, dependencies.
create type tr as range (subtype=text, multirange_type_name=mtr); drop type tr;
select '{[1,2)}' @> 3;
select 3 <@ $$[1,2)$$; select $$a$$ @> 1.5; select int4range(5,1); select numrange(5,1);
prepare a as select $1 @> 3;
prepare b as select $1 && int4range(1,2); execute b('[1,9)'); 
prepare c as select $1 @> int4range(1,2); execute c('[1,9)');
create type tr as range (subtype=text, multirange_type_name=mtr);
create function f(tr) returns text language sql as 'select lower($1)'; create function g(mtr) returns int language sql as 'select 1';
create table trt(a tr, b mtr, c tr[], d int4multirange[]); insert into trt values ('[a,b)','{[a,b),[c,d)}',array['[a,b)'::tr,'[b,c)'],array['{[1,2)}'::int4multirange]);
drop type tr; drop type mtr; drop type tr cascade; \d trt
create schema ss; create type ss.r2 as range(subtype=int8); create table ss.t(x ss.r2, y ss.r2multirange); select ss.r2(1,2); select ss.r2multirange(ss.r2(1,2)); drop schema ss; drop schema ss cascade;
select typname, typtype, typcategory from pg_type where typname like '%r2%';
create type e as enum('a','b','c'); create type er as range(subtype=e); select er('a','c') @> 'b'::e, er('a','b') + er('b','c'), '{[a,b)}'::ermultirange; alter type er rename to er9; select er9('a','b'); \dT er*
create type tr8 as range(subtype=text, collation="C"); select tr8('a','B'); select tr8('B','a'); select tr8('a','b','(]'), tr8('a',null);  select tr8('a','b','x');
explain (costs off, verbose) select * from trt where d[1] @> 3;
-- names that are types of pg_catalog
create type o2 as range(subtype=text, multirange_type_name=numeric); create type o4 as range(subtype=text, multirange_type_name=integer); create type o5 as range(subtype=text, multirange_type_name=date); drop type o5;
