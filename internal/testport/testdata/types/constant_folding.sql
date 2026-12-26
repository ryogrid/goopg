-- Constants are computed when a statement is planned (eval_const_expressions).
create table t(i int, i8 int8, f8 float8, n numeric, tx text, v varchar(10), d date, ts timestamp, tz timestamptz, b bool, ia int[], iv interval, r int4range, jb jsonb, m money, by bytea);
create type mood as enum('sad','ok'); alter table t add mo mood;
create domain pos as int check (value>0);
set timezone='Asia/Tokyo';
create function imm(int) returns int language plpgsql immutable as $$ begin return $1+1; end $$;
create function immn(int) returns int language plpgsql immutable strict as $$ begin raise notice 'x'; return $1+1; end $$;
\pset format unaligned
\pset tuples_only on
explain (verbose, costs off) select 1+1, '5'::int, '5'::int8, '1.50'::numeric, 1.5::int, 3::text, 'a'||'b', 'a'||1, upper('x')||'y', length('abc'), pi(), sqrt(2), 2::float8/3, abs(-3.5), '1 day'::interval*2, date '2020-01-01'+5, date '2020-01-01'+interval '1 day', '2020-01-01 10:00'::timestamptz, '2020-01-01'::timestamp + '1 hour', extract(year from date '2020-01-01'), date_trunc('month', timestamp '2020-05-06'), age(timestamp '2020-05-06', timestamp '2019-01-01') from t;
explain (verbose, costs off) select array[1,2,3], array[1,2]||3, '{1,2}'::int[], array[1,null], array['a','b'], array['a'::text,'b'], (array[1,2])[1], array[[1,2],[3,4]], int4range(1,5), int4range(1,5)*int4range(2,9), '[1,3]'::int4range, 'a'::bytea, '\x01'::bytea||'\x02', '{"a":1}'::jsonb->'a', '{"a":1}'::jsonb->>'a', '{"a": 1}'::json from t;
explain (verbose, costs off) select null::int+1, null||'a', coalesce(null,1), coalesce(null,'a'), nullif(1,1), greatest(1,2), least('a','b'), 1=null, null and true, not true, null is null, 1 is distinct from null, 1 in (1,2), 3 in (1,2), 1=any(array[1,2]), 'x' like 'x%', 'x' ~ 'y', case when 1=1 then 2 else 3 end, case 1 when 1 then 'a' end from t;
explain (verbose, costs off) select 'ok'::mood, 'ok'::mood='sad', 5::oid, 12.345::numeric(4,1), md5('a'), now()::date, to_char(1.5,'9.99'), 1::bool, 'inf'::float8, 'nan'::numeric, 1e20::float8, 1.1::float4, 1.1::float4::float8, -5, - '5'::int, 5!=5, chr(65), ascii('a'), substr('hello',2,3), substring('hello' from 2), position('l' in 'hello'), overlay('abc' placing 'x' from 2) from t;
explain (costs off) select from t where i = '5';
explain (costs off) select from t where i8 = 5+1;
explain (costs off) select from t where f8 > pi();
explain (costs off) select from t where n = 1.5*2;
explain (costs off) select from t where tx = 'a'||'b';
explain (costs off) select from t where v = 'a' || 'b';
explain (costs off) select from t where d > date '2020-01-01' + 30;
explain (costs off) select from t where ts > '2020-01-01'::date;
explain (costs off) select from t where tz > '2020-01-01 00:00+00';
explain (costs off) select from t where b = (1=1);
explain (costs off) select from t where ia = array[1,2];
explain (costs off) select from t where iv > '1 day';
explain (costs off) select from t where r && int4range(1,5);
explain (costs off) select from t where jb @> '{"a":1}';
explain (costs off) select from t where i = any('{1,2}');
explain (costs off) select from t where i in (1+1,3);
explain (costs off) select from t where i = any(array[1,2+3]);
explain (costs off) select from t where tx in ('a','b'||'c');
explain (costs off) select from t where mo = 'ok';
explain (costs off) select from t where m > '5';
explain (costs off) select from t where by = '\x01';
explain (costs off) select from t where i = 5::int8;
explain (costs off) select from t where i8 = 5::int4;
explain (costs off) select from t where i = 5.0;
explain (costs off) select from t where n = 5;
explain (costs off) select from t where f8 = 5;
explain (costs off) select from t where v = 'x'::text;
explain (verbose, costs off) select * from t where i = immn(null);
explain (verbose, costs off) select * from t where tx = null;
explain (costs off) select * from t where i = 1/0;
explain (costs off) select * from t where false and i = 1/0;
explain (costs off) select * from t where i > 0 and case when 1=2 then 1/0 else 2 end = i;
explain (costs off) select 'abc'::int from t;
explain (costs off) select 'abc'::int + 1 from t where false;
explain (costs off) select sqrt(-1) from t where false;
explain (costs off) select 'x'::mood from t where false;
explain (costs off) select 99999::int2 from t where false;
explain (costs off) select '99999'::int2 from t where false;
explain (costs off) select sum(1+1) from t group by i + (1+1) having count(*) > 1+1;
explain (verbose, costs off) values (1+1, upper('a')), (2, 'b');
select 1.5::numeric(5,2), 'abc'::varchar(2) \gdesc
select '5'::int, null::int+1, array[1,2], date '2020-01-01'+5, pi(), 'a'||'b' \gdesc
select f_reg from (values (1)) v(f_reg) where 1 = 2;
explain (costs off) select * from t where i = '0x1F' and i8 = ' 7 ' and f8 = '1e3' and n = '1.50' and tx = 'a';
-- the value of a user's function is not kept for the next statement
create function setting() returns text language plpgsql immutable as $$ begin return current_setting('app.x'); end $$;
create foreign data wrapper w;
create server s foreign data wrapper w;
insert into t(i) values (1);
set app.x = 1;
select i from t where setting() = '1';
select i from t where setting() = '1';
select i from t where setting() = '1';
set app.x = 2;
select i from t where setting() = '1';
-- the smallest number has no negative
SELECT -('-9223372036854775808'::int8);
SELECT -('-2147483648'::int4);
SELECT -('-32768'::int2);
SELECT - -2147483648, -(-2147483647), pg_typeof(-2147483648);
SELECT -(a::int2) FROM (VALUES (-32768)) v(a);
SELECT 'x'::text::int;
