-- NULLIF compares with the operator =, not the texts.
create type nullif_enum as enum ('b', 'a');
select nullif(interval '24:00', '1 day'), nullif(interval '24:00', interval '1 day'), nullif('24:00', interval '1 day'), nullif('\x00'::bytea, '\x00'), nullif('2020-01-01'::date, '2020-01-01');
select nullif(1, 1.0), nullif(1.0, 1), nullif(1.10, 1.1), nullif(0::float8, '-0'), nullif('nan'::float8, 'NaN'), nullif(1::int8, 1::int2);
select nullif('b'::nullif_enum, 'b'), nullif('b'::nullif_enum, 'a'), nullif('ab'::char(5), 'ab'), nullif('ab'::char(5), 'ab '::text), nullif('ab'::text, 'ab'::char(4)), nullif('ab '::varchar, 'ab');
select nullif('2020-01-01 00:00'::timestamp, '2020-01-01'::date), nullif('2020-01-01 00:00+00'::timestamptz, '2020-01-01 01:00+01'), nullif(null, 1), nullif(1, null), nullif(true, 't');
select nullif(x, 'b') from (values ('a'), ('b')) t(x);
select nullif(1, 'a');
select nullif(1, '1'), nullif('1', 1), nullif(1.5, '1.50'), nullif('1.50', 1.5), nullif(1.5::float4, '1.5');
select 1 / nullif(x, 0) from (values (1), (0)) t(x);
