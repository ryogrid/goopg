-- P18-184: float8 becomes float4 from the double, not from its shortest text
select (0.3::float4 + 1.5)::float4, (0.3::float4::float8 + 1.5)::float4, (1.800000011920929::float8)::float4, '1.800000011920929'::float4;
create table ff(a float4, b float8, c float4); insert into ff values (0.3, 1.5, 0); update ff set c = a + b; select * from ff;
insert into ff select a, b, a + b from ff; select c, float4(a+b), cast(a+b as real), array[a+b]::float4[], (a+b)::float4 = c, avg(a), sum(a) from ff group by a,b,c;
prepare p(float8) as insert into ff(c) values ($1) returning c; execute p(1.800000011920929);
create function f(float8) returns float4 language sql as 'select $1::float4'; select f(1.800000011920929);
do $$ declare c float4; d float8 := 1.800000011920929; begin c := d; raise notice '%', c; select d into c; raise notice '%', c; c := 1.800000011920929; raise notice '%', c; end $$;
select 0.3::float4 + 1.5::float4, 0.3::float4 - -1.5::float4, 1.8::float4 * 1.1::float4, 1::float4/3::float4, sum(x), avg(x) from (values (0.3::float4),(1.5::float4)) v(x);
select array[1.800000011920929::float8]::float4[], '{1.800000011920929}'::float8[]::float4[], 1e300::float8::float4;
select 1e-300::float8::float4; select '-0'::float8::float4, 'NaN'::float8::float4, '-Infinity'::float8::float4, 0::float8::float4;
create table fp(a float4) partition by range (a); create table fp1 partition of fp for values from (0) to (10); insert into fp select 1.800000011920929::float8; select * from fp where a = 1.8::float4;
create index on ff(c); set enable_seqscan = off; select c from ff where c = 1.800000011920929::float8::float4 order by c;
create domain fd as float4 check (value < 1.80000005); select 1.800000011920929::float8::fd;
create type fc as (x float4); select row(1.800000011920929::float8)::fc; select json_populate_record(null::fc, '{"x":1.800000011920929}');
do $$ declare c float4[]; begin c := array[1.800000011920929::float8]; raise notice '%', c; c[2] := 1.800000011920929::float8; raise notice '%', c; end $$;
