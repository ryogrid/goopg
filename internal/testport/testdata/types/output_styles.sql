-- The text of values: types x settings x the places where a value becomes text.
\set SHOW_CONTEXT never
set timezone = 'UTC';
create type mood as enum ('happy', 'very sad');
create type tzrange as range (subtype = timestamptz);
create domain dts as timestamptz;
create type comp as (ts timestamptz, d date, i interval, f float8, b bytea, r regclass, a timestamptz[]);
create table v (id int, ts timestamp, tz timestamptz, d date, t time, ttz timetz, i interval, f4 float4, f8 float8, n numeric(8,3),
  b bytea, m mood, c char(5), bo bool, r regclass, ty regtype, u uuid, j jsonb, dt dts, rg daterange, tr tstzrange);
insert into v values (1, '2020-02-03 04:05:06.789', '2020-07-03 04:05:06+00', '2020-02-03', '04:05:06.5', '04:05:06+02',
  '1 year 2 mons -3 days 04:05:06.7', 1.1, 0.1, 12.5, '\x01ff41', 'very sad', 'ab', true, 'v', 'int4', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{"a": 1}',
  '2020-07-03 04:05:06+00', '[2020-01-01,2020-02-01)', '[2020-01-01 00:00:00+00,2020-07-01 00:00:00+00)');
insert into v values (2, '0044-03-15 00:00:00 BC', 'infinity', '-infinity', '24:00', '00:00-08', '-1 mon', 1e20, 1e-7, 0, '\x', 'happy', '', false, '0', '0', null, '[]', null, 'empty', '(,)');
create table av (id int, ts timestamp[], tz timestamptz[], d date[], i interval[], f4 float4[], f8 float8[], b bytea[], m mood[], r regclass[], ty regtype[], c comp, cc comp[], rg daterange[]);
insert into av select 1, array[ts], array[tz, null], array[d], array[i], array[f4], array[f8, 'NaN'], array[b], array[m], array[r], array[ty, 'text'::regtype],
  row(tz, d, i, f8, b, r, array[tz])::comp, array[row(tz, d, i, f8, b, r, array[tz])::comp], array[rg] from v where id = 1;

-- defaults

select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
select ts, tz, d, i, f4, f8, b, m, r, ty, rg from av;
select c, cc from av;
select ts::text, tz::text, d::text, i::text, f4::text, f8::text, b::text, r::text, ty::text, rg::text, dt::text from v order by id;
select ts::text, tz::text, i::text, f8::text, b::text, r::text, c::text, cc::text from av;
select ts || '|', tz || '|', d || '|', i || '|', f4 || '|', f8 || '|', r || '|', bo || '|' from v where id = 1;
select concat(ts, '|', tz, '|', d, '|', i, '|', f4, '|', f8, '|', b, '|', r, '|', bo) from v order by id;
select concat_ws('|', ts, tz, i, f8, b, r) from v where id = 1;
select format('%s %s %s %s %s %s', ts, tz, i, f8, b, r), format('%L %L', tz, i) from v where id = 1;
select array_to_string(tz, '|', '*'), array_to_string(i, '|'), array_to_string(f8, '|'), array_to_string(b, '|'), array_to_string(r, '|') from av;
select string_agg(tz::text, '|' order by id), array_agg(tz order by id), array_agg(i order by id), array_agg(f8 order by id), array_agg(b order by id), array_agg(r order by id) from v;
select array[tz], array[i], array[f4], array[f8], array[b], array[r], array[d] from v where id = 1;
select row(ts, tz, d, i, f4, f8, b, r, rg, array[tz]) from v where id = 1;
select v from v order by id;
select tz[1], i[1], f8[1], b[1], r[1], (c).ts, (c).i, (c).a, (cc[1]).r from av;
select unnest(tz), unnest(i), unnest(f8), unnest(r) from av;
copy v to stdout;
copy av to stdout csv;
do $$ declare x record; begin for x in select * from v order by id loop raise notice '% % % % % % %', x.ts, x.tz, x.i, x.f8, x.b, x.r, x.d; end loop; end $$;

-- SQL standard
set datestyle = 'SQL, DMY'; set timezone = 'America/New_York'; set intervalstyle = sql_standard; set extra_float_digits = 0; set bytea_output = escape; set search_path = '';
select id, ts, tz, d, t, ttz, i from public.v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from public.v order by id;
select ts, tz, d, i, f4, f8, b, m, r, ty, rg from public.av;
select c, cc from public.av;
select ts::text, tz::text, d::text, i::text, f4::text, f8::text, b::text, r::text, ty::text, rg::text, dt::text from public.v order by id;
select ts::text, tz::text, i::text, f8::text, b::text, r::text, c::text, cc::text from public.av;
select ts || '|', tz || '|', d || '|', i || '|', f4 || '|', f8 || '|', r || '|', bo || '|' from public.v where id = 1;
select concat(ts, '|', tz, '|', d, '|', i, '|', f4, '|', f8, '|', b, '|', r, '|', bo) from public.v order by id;
select concat_ws('|', ts, tz, i, f8, b, r) from public.v where id = 1;
select format('%s %s %s %s %s %s', ts, tz, i, f8, b, r), format('%L %L', tz, i) from public.v where id = 1;
select array_to_string(tz, '|', '*'), array_to_string(i, '|'), array_to_string(f8, '|'), array_to_string(b, '|'), array_to_string(r, '|') from public.av;
select string_agg(tz::text, '|' order by id), array_agg(tz order by id), array_agg(i order by id), array_agg(f8 order by id), array_agg(b order by id), array_agg(r order by id) from public.v;
select array[tz], array[i], array[f4], array[f8], array[b], array[r], array[d] from public.v where id = 1;
select row(ts, tz, d, i, f4, f8, b, r, rg, array[tz]) from public.v where id = 1;
select v from public.v order by id;
select tz[1], i[1], f8[1], b[1], r[1], (c).ts, (c).i, (c).a, (cc[1]).r from public.av;
select unnest(tz), unnest(i), unnest(f8), unnest(r) from public.av;
copy public.v to stdout;
copy public.av to stdout csv;
do $$ declare x record; begin for x in select * from public.v order by id loop raise notice '% % % % % % %', x.ts, x.tz, x.i, x.f8, x.b, x.r, x.d; end loop; end $$;

-- postgres_verbose
reset search_path; set datestyle = 'German'; set timezone = 'Asia/Kolkata'; set intervalstyle = postgres_verbose; set extra_float_digits = -3;
select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
select ts, tz, d, i, f4, f8, b, m, r, ty, rg from av;
select c, cc from av;
select ts::text, tz::text, d::text, i::text, f4::text, f8::text, b::text, r::text, ty::text, rg::text, dt::text from v order by id;
select ts::text, tz::text, i::text, f8::text, b::text, r::text, c::text, cc::text from av;
select ts || '|', tz || '|', d || '|', i || '|', f4 || '|', f8 || '|', r || '|', bo || '|' from v where id = 1;
select concat(ts, '|', tz, '|', d, '|', i, '|', f4, '|', f8, '|', b, '|', r, '|', bo) from v order by id;
select concat_ws('|', ts, tz, i, f8, b, r) from v where id = 1;
select format('%s %s %s %s %s %s', ts, tz, i, f8, b, r), format('%L %L', tz, i) from v where id = 1;
select array_to_string(tz, '|', '*'), array_to_string(i, '|'), array_to_string(f8, '|'), array_to_string(b, '|'), array_to_string(r, '|') from av;
select string_agg(tz::text, '|' order by id), array_agg(tz order by id), array_agg(i order by id), array_agg(f8 order by id), array_agg(b order by id), array_agg(r order by id) from v;
select array[tz], array[i], array[f4], array[f8], array[b], array[r], array[d] from v where id = 1;
select row(ts, tz, d, i, f4, f8, b, r, rg, array[tz]) from v where id = 1;
select v from v order by id;
select tz[1], i[1], f8[1], b[1], r[1], (c).ts, (c).i, (c).a, (cc[1]).r from av;
select unnest(tz), unnest(i), unnest(f8), unnest(r) from av;
copy v to stdout;
copy av to stdout csv;
do $$ declare x record; begin for x in select * from v order by id loop raise notice '% % % % % % %', x.ts, x.tz, x.i, x.f8, x.b, x.r, x.d; end loop; end $$;

-- iso_8601
reset search_path; set datestyle = 'Postgres, DMY'; set timezone = 'UTC'; set intervalstyle = iso_8601; set extra_float_digits = 3;
select id, ts, tz, d, t, ttz, i from v order by id;
select id, f4, f8, n, b, m, c, bo, r, ty, u, j, dt, rg, tr from v order by id;
select ts, tz, d, i, f4, f8, b, m, r, ty, rg from av;
select c, cc from av;
select ts::text, tz::text, d::text, i::text, f4::text, f8::text, b::text, r::text, ty::text, rg::text, dt::text from v order by id;
select ts::text, tz::text, i::text, f8::text, b::text, r::text, c::text, cc::text from av;
select ts || '|', tz || '|', d || '|', i || '|', f4 || '|', f8 || '|', r || '|', bo || '|' from v where id = 1;
select concat(ts, '|', tz, '|', d, '|', i, '|', f4, '|', f8, '|', b, '|', r, '|', bo) from v order by id;
select concat_ws('|', ts, tz, i, f8, b, r) from v where id = 1;
select format('%s %s %s %s %s %s', ts, tz, i, f8, b, r), format('%L %L', tz, i) from v where id = 1;
select array_to_string(tz, '|', '*'), array_to_string(i, '|'), array_to_string(f8, '|'), array_to_string(b, '|'), array_to_string(r, '|') from av;
select string_agg(tz::text, '|' order by id), array_agg(tz order by id), array_agg(i order by id), array_agg(f8 order by id), array_agg(b order by id), array_agg(r order by id) from v;
select array[tz], array[i], array[f4], array[f8], array[b], array[r], array[d] from v where id = 1;
select row(ts, tz, d, i, f4, f8, b, r, rg, array[tz]) from v where id = 1;
select v from v order by id;
select tz[1], i[1], f8[1], b[1], r[1], (c).ts, (c).i, (c).a, (cc[1]).r from av;
select unnest(tz), unnest(i), unnest(f8), unnest(r) from av;
copy v to stdout;
copy av to stdout csv;
do $$ declare x record; begin for x in select * from v order by id loop raise notice '% % % % % % %', x.ts, x.tz, x.i, x.f8, x.b, x.r, x.d; end loop; end $$;
