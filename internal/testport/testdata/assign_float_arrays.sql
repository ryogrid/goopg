select nullif(array[1,2], '{1, 2}'), nullif(array[1,2], '{1,3}'), nullif('{1, 2}', array[1,2]), nullif(array['a'], '{ a }'), nullif('{1, 2}'::int[], array[1,2]), nullif(array[1.0,2], '{1,2.0}');
select array[1.5,2.5]::int[], array[1.5,2.5]::float8[]::int[], array[2.5::float4]::int8[], (1/7.0::float8)::numeric(5,2), array[1/7.0::float8]::numeric[], array[1,2]::float8[], array[1.5]::float8[], '{1.5,NULL}'::float8[]::numeric[], array[array[1.5,2.5]]::int[], array[123456789.123]::float4[], array[1e300::float8]::int[];
select nullif('a'::char(3), 'a'), nullif(1.0, 1), nullif(1, 1.0::float8), nullif('2020-01-01'::date, '2020-01-01 00:00'::timestamp);
prepare p3(int[]) as select $1; execute p3(array[1.5,2]);
select round(2.5::float8), round(-0.5::float8), round(1/7.0::float8), trunc(2.7::float8), round(2.5::float4), round((2.675::float8)::numeric, 2), power(2::float8, 0.5)::numeric, sum(x)::numeric from (values (0.1::float8), (0.2)) v(x); 
create table q(n numeric, m numeric(6,2), i int, s smallint, b bigint, na numeric[], ia int[]); copy q(n, m) from stdin;
0.14285714285714285	2.675
\.
insert into q(na, ia) values (array[1/7.0::float8], array[2.5::float8]); insert into q(na, ia) select array[1/7.0::float8], array[2.5::float8]; update q set na = array[1/3.0::float8] where n is null; update q set ia[1] = 4.5::float8, na[2] = 1/7.0::float8 where n is null; select * from q;
create function rf(float8) returns numeric language sql as 'select $1'; select rf(1/7.0::float8); create function rn(numeric) returns numeric language sql as 'select $1'; select rn((1/7.0::float8)::numeric); create function ri(float8) returns int language plpgsql as 'begin return $1; end'; select ri(2.5), ri(3.5); create function rm(float8) returns numeric language plpgsql as 'begin return $1; end'; select rm(1/7.0::float8);
select 1/7.0::float8 union all select 0.1::numeric; select coalesce(null::numeric, 1/7.0::float8); select case when true then 1/7.0::float8 else 1::numeric end; select 'NaN'::float8::numeric, 'Infinity'::float8::numeric, '-Infinity'::float4::numeric, 'NaN'::float8::int;
select 1e20::float8::numeric, 1e-20::float8::numeric, 1.5e308::float8::numeric = 1.5e308, 0.1::float4::numeric, 16777217::float4::numeric, '-0'::float8::numeric;
create type nt as (n numeric, i int); create function rt() returns nt language sql as 'select 1/7.0::float8, 2.5::float8'; select rt(); select * from rt();
create function rs() returns setof numeric language sql as 'select x from (values (1/7.0::float8),(2)) v(x)'; select rs(); select * from rs();
create function ro(out a numeric, out b int) language sql as 'select 1/7.0::float8, 3.5::float8'; select ro(); create function rtb() returns table(a numeric, b int) language sql as 'select 1/7.0::float8, 3.5::float8'; select * from rtb();
create function rr() returns numeric language sql as 'insert into q(m) values (1) returning 1/7.0::float8'; select rr(); select count(*) from q;
create procedure pr(inout a numeric) language plpgsql as 'begin a := 1/7.0::float8; end'; call pr(1); create function rfa(numeric[]) returns numeric[] language sql as 'select $1'; select rfa(array[1/7.0::float8]::numeric[]);
