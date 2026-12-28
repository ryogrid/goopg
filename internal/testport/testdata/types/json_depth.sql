-- The depth of json and jsonb is limited by max_stack_depth, wherever a value is read.
-- Without the limit the server ended.
create table d (n int, a text, o text);
insert into d select n, repeat('[', n) || repeat(']', n), repeat('{"a":', n) || '1' || repeat('}', n) from (values (1000), (14000), (1000000)) v(n);
select length(a::json::text), length(o::json::text) from d where n = 14000;
select length(a::jsonb::text), length(o::jsonb::text) from d where n = 14000;
select a::json from d where n = 1000000;
select o::json from d where n = 1000000;
select a::jsonb from d where n = 1000000;
select o::jsonb from d where n = 1000000;
select left(a, 500000)::json from d where n = 1000000;
select repeat('[', 1000000)::json;
select repeat('[', 1000000)::jsonb;
-- functions
select json_array_length(('[' || a || ']')::json), jsonb_typeof(a::jsonb), length(jsonb_strip_nulls(o::jsonb)::text), length((o::jsonb -> 'a')::text), length((o::jsonb || '{"b": 2}')::text) from d where n = 14000;
select length((a::json -> 0)::text), length(a::json ->> 0), (select count(*) from json_array_elements(a::json)) from d where n = 14000;
create type jr as (a int[], j jsonb);
select length((json_populate_record(null::jr, ('{"j":' || a || '}')::json)).j::text) from d where n = 14000;
select json_populate_record(null::jr, ('{"j":' || a || '}')::json) from d where n = 1000000;
select * from d, json_to_record(('{"a":' || d.a || '}')::json) as x(j json) where n = 1000000;
select jsonb_populate_record(null::jr, ('{"a":' || a || '}')::jsonb) from d where n = 14000;
select jsonb_populate_record(null::jr, '{"a":[[[[[[[]]]]]]]}');
select jsonb_populate_record(null::jr, '{"a":[[[[[[[1]]]]]]]}');
select jsonb_populate_record(null::jr, '{"a":[[[[[[1]]]]]]}');
-- columns and COPY
create table t (j json, b jsonb);
insert into t(j) select a::json from d where n = 1000000;
insert into t(b) select o::jsonb from d where n = 1000000;
insert into t(b) select o::jsonb from d where n = 14000;
create table u (like t);
\set f `echo ${TMPDIR:-/tmp}/goopg-json-depth-$$`
copy (select b from t) to :'f' (format binary);
copy u(b) from :'f' (format binary);
select count(b), max(length(b::text)) from u;
copy (select a from d where n = 1000000) to :'f';
\set SHOW_CONTEXT never
copy u(j) from :'f';
copy u(b) from :'f';
\! rm -f ${TMPDIR:-/tmp}/goopg-json-depth-*
-- max_stack_depth
show max_stack_depth;
set max_stack_depth = '100kB';
show max_stack_depth;
select length(a::json::text) from d where n = 1000;
select length(a::json::text) from d where n = 14000;
select length(a::jsonb::text) from d where n = 14000;
select '[1, {"a": 2}]'::jsonb;
set max_stack_depth = 99;
set max_stack_depth = '1GB';
reset max_stack_depth;
select name, setting, unit, boot_val, reset_val, source, context from pg_settings where name = 'max_stack_depth';
drop table d, t, u;
drop type jr;
