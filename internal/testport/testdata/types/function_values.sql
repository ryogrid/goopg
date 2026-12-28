-- P18-158: values of built-in functions that were wrong
select 1 << -3, 1 << 33, 1::int2 << 17, 1::int2 << -1, 1::int8 << 65, 1::int8 << -1, 256 >> 33, 256 >> -30, (-256)::int8 >> 66, (-7)::int2 >> 18, 1 << 31, 3 << 30;
create table t(a int, b int2, c int8, n int); insert into t values (1, 1, 1, -3), (5, -5, -5, 33), (null, 1, 1, null), (7, 7, 7, 15);
select a << n, b << n, c << n, a >> n, b >> n, c >> n, int4shl(a, n), int2shr(b, n) from t; select * from t where a << n = -536870912;
set timezone = 'America/New_York';
select uuid_extract_timestamp('00000000-0000-1000-8000-0000000000ff'::uuid), uuid_extract_timestamp('ffffffff-ffff-1fff-8000-0000000000ff'::uuid), uuid_extract_timestamp('C232AB00-9414-11EC-B3C8-9F6BDECED846'), uuid_extract_timestamp('017F22E2-79B0-7CC3-98C4-DC0C0C07398F'), uuid_extract_timestamp('ffffffff-ffff-7CC3-98C4-DC0C0C07398F'), uuid_extract_timestamp('017F22E2-79B0-4CC3-98C4-DC0C0C07398F');
select pg_size_pretty(2.50), pg_size_pretty(10240.00), pg_size_pretty(12345678.9), pg_size_pretty(-2.50), pg_size_pretty(10239.990);
select btint2cmp(5::int2, -2::int2), btcharcmp('a', 'd'), btoidcmp(4, 2), btint24cmp(5::int2, 1), btboolcmp(true, false), sign(byteacmp('ab', 'abcd')), sign(uuid_cmp('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a00'));
select float8_accum('{0,1,2}', 0.5), float8_combine('{1,2,0}', '{2,5,4}'), float8_combine('{0,2,0}', '{2,5,4}'), float8_regr_accum('{1,2,0,3,0,0}', 1, 2.5), float8_regr_combine('{1,2,0,3,0,0}', '{2,2,1,3,1,7}');
select float8_accum('{3,4,5}', 'inf'), float8_accum('{0,0,0}', 'inf'), float8_accum(null, 1);
select float8_accum('{3,1e308,5}', 1.7e308); select float8_accum('{1,2}', 1); select float8_combine('{1,2}', '{1,2,3}'); select float8_regr_accum('{1,2}', 1, 2); select float8_accum('{1,2,null}', 1);
create aggregate my_dev(float8) (sfunc = float8_accum, stype = float8[], combinefunc = float8_combine, initcond = '{0,0,0}'); select my_dev(a) from t;
