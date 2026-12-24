-- NULLIF returns its first argument as the operator = takes it.
select nullif('ab'::char(5), 'ab '::text), pg_typeof(nullif('ab'::char(5), 'ab '::text)), pg_typeof(nullif('ab'::char(5), 'ab ')), pg_typeof(nullif('x'::char(5), 'ab'::varchar)), pg_typeof(nullif('x'::varchar, 'ab'::char(3))), pg_typeof(nullif('x'::text, 'ab'::char(3)));
select nullif(1, 1.0), nullif(2, 1.0), pg_typeof(nullif(1, 1.0)), pg_typeof(nullif(1.0, 1)), pg_typeof(nullif(1, 2::int8)), pg_typeof(nullif(1::int2, 2)), pg_typeof(nullif(2::int8, 1));
select pg_typeof(nullif(1, 1::float8)), pg_typeof(nullif(1.5, 1::float8)), pg_typeof(nullif(1.5, 1::float4)), pg_typeof(nullif(1::float4, 1::float8)), pg_typeof(nullif(1::float4, 1)), pg_typeof(nullif(1::int8, 1::float4)), pg_typeof(nullif(1::float4, 1.5));
select pg_typeof(nullif(date '2020-01-01', timestamptz '2020-01-01')), pg_typeof(nullif(timestamp '2020-01-01', date '2020-01-01')), pg_typeof(nullif(time '1:00', timetz '1:00')), pg_typeof(nullif(time '1:00', interval '1:00')), pg_typeof(nullif(interval '1:00', time '1:00'));
select pg_typeof(nullif('a'::name, 'b'::text)), pg_typeof(nullif('a'::text, 'b'::name)), pg_typeof(nullif('a'::varchar, 'b')), pg_typeof(nullif('1.2.3.4'::cidr, '1.2.3.4'::inet)), pg_typeof(nullif(1, 2::oid)), pg_typeof(nullif(2::oid, 1)), pg_typeof(nullif('a', 'b')), pg_typeof(nullif(null, 1)), pg_typeof(nullif('1', 1)), pg_typeof(nullif('pg_class'::regclass, 1::oid)), pg_typeof(nullif(1::oid, 'pg_class'::regclass));
create table nullif_t (a int, b numeric(8,2), c char(4), d varchar(5), e numeric(5,1));
insert into nullif_t values (1, 1, 'ab', 'ab', 1), (2, 1, 'ab', 'cd', 7);
create table nullif_t2 as select nullif(a, b) ab, nullif(b, a) ba, nullif(c, d) cd, nullif(b, e) be, nullif(c, 'x') cx, nullif(d, 'x') dx from nullif_t;
select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'nullif_t2'::regclass and attnum > 0 order by attnum;
select *, length(cd) from nullif_t2;
prepare p (int) as select nullif($1, 1.5), nullif(a, $1) from nullif_t; execute p(1);
