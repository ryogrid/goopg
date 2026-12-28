-- Values whose text could differ between the two engines or with the settings of a session. Rows of p = 1 and p = 2 have the same values.
\set ON_ERROR_STOP off
\pset null NULL
create function fill(q int) returns void language plpgsql as $$ begin
insert into ty values
 (q, 1, 0.1, 0.1, 0.1000, '2024-02-29 23:59:59.999999', '2024-07-01 12:00:00+09', '2024-02-29', '23:59:59.5', '1 year 2 mons -3 days 04:05:06.789', '\x00ff10', '{1,NULL,3}', '{"a,b","q\"x",NULL,"NULL",""}', '{"b": 1, "a": [1.10, null, "é"]}', '{"b": 1,  "a":2}', 'A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11', true, 'ab', 'ab ', 9223372036854775807, '10.1.2.3/8', B'10110', '[1,5)'),
 (q, 2, 1e308, 3.4028235e38, 123456789012345678901234567890.123456789, '0044-03-15 00:00:00 BC', '1883-11-18 12:03:57+00', '4713-01-01 BC', '24:00', '-1 day -00:00:01', '', '{}', '{}', '[]', 'null', null, false, '', '', -9223372036854775808, '::1', B'', 'empty'),
 (q, 3, 'NaN', 'Infinity', 'NaN', 'infinity', '-infinity', 'infinity', '00:00', '0', '\xdeadbeef5c27', '[0:1]={7,8}', '{{a,b},{c,d}}', '"x\ty"', '" "', null, null, 'a''\b', E'l1\nl2\\', 0, '192.168.0.0/16', B'1', '(,3)'),
 (q, 4, '-Infinity', 1.17549435e-38, -0.00, '294276-12-31 23:59:59.999999', '1901-12-13 20:45:52+00', '5874897-12-31', '00:00:00.000001', '178000000 years', '\x5c', '{{1,2},{3,4}}', '{" lead","tr ","{}"}', 'true', '[ ]', null, null, null, null, null, null, null, '[2,)'),
 (q, 5, 0.30000000000000004, 16777216, 1e-20, '1999-12-31 00:00', '2024-10-27 01:30:00+00', '0001-01-01', '12:34:56.123456', '1 mon 30 days 720:00:00', '\x7f80', null, null, '1e2', '1E2', null, null, 'é', 'ß', 1, null, null, null),
 (q, 6, 5e-324, 1e-45, 1e20, null, null, null, null, 'infinity', null, null, null, 'null', null, null, null, null, null, null, null, null, null); end $$;
select fill(1); select fill(2);
\echo values
select * from ty order by id, p;
\echo the two shards agree
select id from ty a join ty b using (id) where a.p = 1 and b.p = 2 and (a.f8, a.f4, a.n::text, a.ts, a.tz, a.d, a.t, a.iv::text, a.b, a.ia, a.ta, a.j, a.js::text, a.u, a.bo, a.ch, a.vc, a.i8, a.ip, a.bi, a.r) is distinct from
 (b.f8, b.f4, b.n::text, b.ts, b.tz, b.d, b.t, b.iv::text, b.b, b.ia, b.ta, b.j, b.js::text, b.u, b.bo, b.ch, b.vc, b.i8, b.ip, b.bi, b.r);
\echo settings of the session
set timezone = 'America/New_York'; set datestyle = 'SQL, DMY'; set intervalstyle = 'iso_8601'; set extra_float_digits = 0; set bytea_output = 'escape';
select p, id, f8, f4, ts, tz, d, iv, b from ty order by id, p;
select p, id from ty where tz = '01/07/2024 12:00:00 JST' or d = '29/02/2024' or ts > '01/02/2024' order by 1, 2; select p, id from ty where iv = 'P1Y2M-3DT4H5M6.789S' order by 1;
insert into ty (p, id, ts, tz, d, iv) values (1, 10, '03/04/2024 05:06', '03/04/2024 05:06', '03/04/2024', 'PT5M'), (2, 10, '03/04/2024 05:06', '03/04/2024 05:06', '03/04/2024', 'PT5M'); select p, ts, tz, d, iv from ty where id = 10 order by 1;
update ty set tz = tz + interval '1 day', d = d + 1, ts = tz where id = 10 returning ts, tz, d; reset timezone; reset datestyle; reset intervalstyle; reset extra_float_digits; reset bytea_output;
set timezone = 'Asia/Tokyo'; select p, extract(hour from tz) h, date_trunc('day', tz), tz::date, tz::text, to_char(tz, 'YYYY-MM-DD HH24:MI TZ') from ty where id in (1, 5, 10) order by id, p;
select p, id from ty where tz::date = '2024-10-27' order by 1; select p, count(*) from ty where date_trunc('day', tz) = '2024-07-01 00:00+09' group by 1 order by 1; reset timezone;
\echo conditions
select p, id from ty where f8 = 0.1 or f8 = 'NaN' or f8 > 1e300 order by 1, 2; select p, id from ty where f4 = 0.1::real or f4 = 1e-45 order by 1, 2; select p, id from ty where f8 = 0.1::real::float8 or f8 = 0.30000000000000004 or f8 = 5e-324 order by 1, 2;
select p, id from ty where n = 0.1 or n = 'NaN' or n = 0 order by 1, 2; select p, id from ty where b = '\x00ff10' or b = '\x5c' or b = '' order by 1, 2; select p, id from ty where ia = '{1,NULL,3}' or 7 = any(ia) or ia = '{}' order by 1, 2;
select p, id from ty where ta @> array['NULL', ''] or ta = '{{a,b},{c,d}}' order by 1, 2; select p, id from ty where j = '{"a": [1.1, null, "é"], "b": 1.0}' or j->>'b' = '1' or j = '100' order by 1, 2; select p, id from ty where j ? 'a' or j @> '[]' order by 1, 2;
select p, id from ty where ch = 'ab' or ch = 'ab   ' or ch = '' order by 1, 2; select p, id from ty where vc = 'ab' or vc = 'ab ' or vc = E'l1\nl2\\' order by 1, 2; select p, id from ty where ch = E'a''\\b' order by 1, 2; select p, id from ty where length(ch) = 2 or ch like 'ab%' order by 1, 2;
select p, id from ty where u = 'a0eebc999c0b4ef8bb6d6bb9bd380a11' or bo is false or bo is unknown and id < 4 order by 1, 2; select p, id from ty where ip << '10.0.0.0/8' or ip = '::1' or bi = B'10110' order by 1, 2; select p, id from ty where r @> 2 or r && '[4,6)' or isempty(r) order by 1, 2;
select p, id from ty where iv > '1 year' or iv = '61 days' order by 1, 2; select p, id from ty where ts = 'infinity' or d < '0001-01-01' or tz < '1900-01-01 00:00+00' order by 1, 2; select p, id from ty where (id, f8) in ((1, 0.1), (3, 'NaN')) order by 1, 2; select p, id from ty where t between '12:00' and '24:00' order by 1, 2;
\echo aggregates and order
select p, max(f8), min(f8), min(f4), max(n), min(ts), max(tz), min(d), max(iv), max(ch), min(vc), bool_or(bo), max(ip) from ty group by p order by p; select sum(f4), sum(n) from ty where id in (1, 5); select avg(f8), sum(f8), var_samp(f8), avg(n), avg(iv) from ty where id in (1, 5);
select array_agg(f8 order by f8, p), array_agg(n order by n, p) from ty; select jsonb_agg(j order by id, p) from ty; select id, p from ty order by f8 desc nulls last, p; select id, p from ty order by n, p; select id, p from ty order by iv nulls first, p; select id, p from ty order by ch, vc nulls first, id, p; select id, p from ty order by j, p, id; select id, p from ty order by ia nulls first, b, p, id; select id, p from ty order by r, ip, bi, p, id;
\echo changes with parameters
prepare u (float8, numeric, timestamptz, text[], jsonb, bytea, interval) as update ty set f8 = $1, n = $2, tz = $3, ta = $4, j = $5, b = $6, iv = $7 where id = 6 and f8 = 5e-324 returning p, f8, n, tz, ta, j, b, iv;
execute u (0.1::real, 1.500, '2024-03-10 02:30 America/New_York', array['x"y', null, E'\\'], '{"k":"\u00e9"}', '\x0001', '1 mon -1 day'); update ty set f8 = f8 * 3, n = n / 7, ia = ia || 5, j = j || '{"z": 0.10}', vc = vc || 'é', r = r * '[2,4)' where id in (1, 2) returning p, id, f8, n, ia, j, vc, r;
insert into ty (p, id, ch, vc) values (1, 20, 'toolong', ''); insert into ty (p, id, ch, vc) values (2, 20, 'toolong', ''); insert into ty (p, id, j) values (2, 21, '{bad'); insert into ty (p, id, f4) values (1, 22, 1e39::float8); insert into ty (p, id, f4) values (2, 22, 1e39::float8);
select p, id, 1 / (id - 1) from ty where id < 3 and p = 1; select p, id from ty where p = 1 and 1 / (id - 1) > 0; select p, id from ty where p = 2 and 1 / (id - 1) > 0; select p, vc::int from ty where p = 1 and id = 1; delete from ty where f8 = 'NaN' returning p, id, f8, ta;
