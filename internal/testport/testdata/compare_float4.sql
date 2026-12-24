-- float4 with float8 and numeric: both sides are float8
select 7.1::float4 = 7.1::float8, 7.1::float4 < 7.1::float8, 7.1::float4 = 7.1, 7.5::float4 = 7.5, 7.1::float4 = '7.1';
create table t1 (id int, f float4, g float8, n numeric);
insert into t1 select i, i + 0.1, i + 0.1, i + 0.1 from generate_series(0, 20) i;
select f = g, f = n, g = n, f = id, f + g, f * 1.0, f + n, f::float8, f::numeric from t1 where id in (1, 7) order by id;
select count(*) from t1 where f = 7.1;
select count(*) from t1 where g = 7.1;
select count(*) from t1 where f between 1.1 and 2.1;
-- joins, subqueries, lists
select count(*) from t1 a join t1 b on a.f = b.g;
select count(*) from t1 a join t1 b on a.g = b.n;
select count(*) from t1 a left join t1 b on a.f = b.f and b.f = a.g where b.f is null;
select count(*) from t1 where g in (select f from t1);
select count(*) from t1 where f in (select n from t1);
select count(*) from t1 where f not in (select g from t1);
select count(*) from t1 where f in (1.1, 2.1);
select count(*) from t1 where f in (1.1, 2.1::float8, 3);
select count(*) from t1 where f not in (1.1, 2.1, g);
select count(*) from t1 where f = any('{1.1,2.1}'::float8[]);
select count(*) from t1 where f = any('{1.1,2.1}'::float4[]);
select count(*) from t1 where g = any('{1.1,2.1}'::float4[]);
select count(*) from t1 where f = any(array[1.1, 2.1]);
select count(*) from t1 where (f, id) = (g, id);
-- expressions
select case f when 1.1 then 1 when 1.1::float4 then 2 end, nullif(f, g), nullif(f, 1.1::float4), f is distinct from g, coalesce(f, g), least(f, n) from t1 where id = 1;
select f from t1 where id = 1 union select g from t1 where id = 1;
select array[f, g], array[f]::float8[], array[f]::float8[] = array[g] from t1 where id = 1;
-- partitions, constraints, functions, parameters
create table pf (f float4) partition by list (f);
create table pf1 partition of pf for values in (1.1);
create table pf2 partition of pf for values in (1.5);
insert into pf values (1.1), (1.5);
select * from pf where f = 1.1;
select * from pf where f = 1.5;
select * from pf where f = 1.1::float4;
create table ck (f float4 check (f <> 1.1));
insert into ck values (1.1);
create function f(c float4) returns text language plpgsql as $$ begin return (c = 7.1)::text || (c = 7.1::float4)::text || (c + 1.0::float8)::text; end $$;
select f(7.1);
prepare p2(float8) as select count(*) from t1 where f = $1;
execute p2(1.1);
