-- The text of values: types x settings x the places where a value becomes text.
\set SHOW_CONTEXT never
set timezone = 'UTC';
create type mood as enum ('happy', 'very sad');
create domain dts as timestamptz;
create table v (id int, ts timestamp, tz timestamptz, d date, t time, ttz timetz, i interval, f4 float4, f8 float8, n numeric(8,3),
  b bytea, m mood, c char(5), bo bool, r regclass, ty regtype, u uuid, j jsonb, dt dts, rg daterange, tr tstzrange);
insert into v values (1, '2020-02-03 04:05:06.789', '2020-07-03 04:05:06+00', '2020-02-03', '04:05:06.5', '04:05:06+02',
  '1 year 2 mons -3 days 04:05:06.7', 1.1, 0.1, 12.5, '\x01ff41', 'very sad', 'ab', true, 'v', 'int4', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{"a": 1}',
  '2020-07-03 04:05:06+00', '[2020-01-01,2020-02-01)', '[2020-01-01 00:00:00+00,2020-07-01 00:00:00+00)');
insert into v values (2, '0044-03-15 00:00:00 BC', 'infinity', '-infinity', '24:00', '00:00-08', '-1 mon', 1e20, 1e-7, 0, '\x', 'happy', '', false, '0', '0', null, '[]', null, 'empty', '(,)');

-- defaults

select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
copy v to stdout;

-- SQL standard
set datestyle = 'SQL, DMY'; set timezone = 'America/New_York'; set intervalstyle = sql_standard; set extra_float_digits = 0; set bytea_output = escape; set search_path = '';
select id, ts, tz, d, t, ttz, i from public.v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from public.v order by id;
copy public.v to stdout;

-- postgres_verbose
reset search_path;
set datestyle = 'German'; set timezone = 'Asia/Kolkata'; set intervalstyle = postgres_verbose; set extra_float_digits = -3;
select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
copy v to stdout;

-- iso_8601
set datestyle = 'Postgres, DMY'; set timezone = 'UTC'; set intervalstyle = iso_8601; set extra_float_digits = 3;
select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
copy v to stdout;

-- numbers in geometric values, money, and the changed setting of a running query
set extra_float_digits = 0; set intervalstyle = postgres; set datestyle = iso; set lc_monetary = 'C';
select point(1.0/3, 2), box(point(0.1::float8 + 0.2, 1e30), point(0, 0)), '1.1'::float4::float8, 1.0::float8 / 3, 1234567.891::float4, '{1.1,2,0.3333333333333333333}'::line, 'NaN'::float8, '12.5'::money;
select n, interval '1 day 2 hours' * n, set_config('intervalstyle', 'iso_8601', false) from generate_series(1, 2) n;
-- a sign before an interval in the style sql_standard
create table iv (i interval);
set intervalstyle = sql_standard;
select interval '-1 2:03:04', '-1 2:03:04'::interval, '-1-2 3 4:05:06'::interval, '-1 +2:03:04'::interval, '-1 day 2 hours'::interval, interval '-1 day 2 hours', '-1 2:03'::interval day to minute;
insert into iv values ('-1 2:03:04');
set intervalstyle = postgres;
select i, interval '-1 2:03:04' from iv;
