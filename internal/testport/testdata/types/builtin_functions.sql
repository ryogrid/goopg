-- built-in functions called by their OID: inet, point, jsonb, OVERLAPS, make_interval
set timezone = 'UTC';
select int4eq(1,2), btint4cmp(1,2), texteq('a','a'), int4pl(1,2), text_lt('a','b'), numeric_add(1.5,2), timestamp_pl_interval('2020-01-01','1 day'), int4_numeric(5);
select date_eq('2020-01-01','2020-01-01'), booleq(true,false), int8um(5::int8), textcat('a','b'), float8mul(2,3), interval_mul('1 day',2);
select make_interval(1,2), make_interval(days => 3, hours => 4), make_interval(secs => 1.5);
select (date '2020-01-01', date '2020-01-05') overlaps (date '2020-01-04', date '2020-01-06');
select (time '10:00', interval '1 hour') overlaps (time '10:30', interval '1 hour');
select (timestamp '2020-01-01', interval '1 hour') overlaps (timestamp '2020-01-01 01:00', timestamp '2020-01-02'), overlaps(time '10:00', time '11:00', time '10:30', time '12:00');
select (timestamptz '2020-01-01', null) overlaps (timestamptz '2020-01-01 01:00', timestamptz '2020-01-02');
select (1,2,3) overlaps (1,2); select (1,2) overlaps (1,2,3);
select jsonb_typeof('{"a":1}'), json_typeof('[1]'), jsonb_typeof('null'), jsonb_typeof('1'), jsonb_typeof('"x"'), jsonb_typeof('true'), json_typeof(null);
select host(inet '1.2.3.4/24'), text(inet '1.2.3.4'), abbrev(cidr '10.1.0.0/16'), abbrev(inet '10.1.0.0/16'), family(inet '::1'), masklen(inet '1.2.3.4/24'), netmask(inet '1.2.3.4/24'), network(inet '1.2.3.4/24'), broadcast(inet '1.2.3.4/24'), hostmask(inet '1.2.3.4/24'), set_masklen(inet '1.2.3.4/24', 16), set_masklen(cidr '1.2.3.0/24', 16), inet_same_family('1.2.3.4','::1'), inet_merge('1.2.3.4','1.2.9.4');
select inet '1.2.3.4' && inet '1.2.3.0/24', inet '1.2.3.4' << inet '1.2.3.0/24', inet '1.2.3.0/24' >>= inet '1.2.3.4', inet '1.2.3.4' + 5, inet '1.2.3.9' - inet '1.2.3.4', ~ inet '1.2.3.4', inet '1.2.3.4' & inet '255.0.0.0', inet '1.2.3.4' | inet '0.0.0.255', inet '1.2.3.4' - 3;
select point '(1,2)' ~= point '(1,2)', point '(1,2)' <-> point '(4,6)', point '(1,1)' <@ box '((0,0),(2,2))', point '(1,2)' + point '(1,1)', point '(1,2)' << point '(3,3)', box '((0,0),(2,2))' && box '((1,1),(3,3))', circle '<(0,0),1>' @> point '(0,0)';
select point '(1,2)' = point '(1,2)';
select '{"a":1,"b":[1,2]}'::jsonb ? 'a', '{"a":1}'::jsonb ?| array['b','a'], '{"a":1}'::jsonb ?& array['b','a'], '{"a":1}'::jsonb @> '{"a":1}', '{"a":1,"b":2}'::jsonb - 'a', '{"a":1}'::jsonb || '{"c":2}', '{"a":{"b":1}}'::jsonb #- '{a,b}', '{"a":1,"b":2}'::jsonb - array['a','b'], '[1,2,3]'::jsonb - 1;
\pset tuples_only on
select 'ab  '::char(4) ~<~ 'ab b'::char(4), 'ab  '::char(4) ~>=~ 'ab'::char(4), 'ab  '::char(6) ~<~ 'ab'::char(3), 'a' ~<~ 'B', 'abc' ^@ 'ab', starts_with('abc','bc');
select time '10:00' + date '2020-01-02', timedate_pl(time '10:00', date '2020-01-02'), '0/10'::pg_lsn + 2, pg_lsn_pli('0/10',2), 2+'0/10'::pg_lsn, numeric_pl_pg_lsn(2,'0/10');
select '0/10'::pg_lsn + 2.5; select '1 day 02:00'::interval + '09:00+02'::timetz;
select '6.5'::double precision * '3 hours'::interval, mul_d_interval('6.5'::double precision, '3 hours'::interval);
select box '(1,1),(0,0)' + point '(1,1)', box '(1,1),(0,0)' * point '(0,1)', path '[(0,0),(1,1)]' - point '(1,1)', circle '<(1,1),2>' / point '(0,2)', circle '<(1,1),2>' * point '(3,4)', point '(1,1)' / point '(0,0)';
select point '(1e300,1e300)' * point '(1e300,1)';
select '(1,2)'::point + '(1,1)', '{"a":1}'::jsonb - 'a', '[1,2]'::jsonb - 1, '[1,"a"]'::jsonb - 'a'; select '1'::jsonb - 'a'; select '{"a":1}'::jsonb - 1; select '[1]' #- '{x}';
select '{"a":[1,{"b":2}]}'::jsonb #- '{a,-1,b}', '{"a":[1,{"b":2}]}'::jsonb #- '{a,x}'; select '{"a":[1,{"b":2}]}'::jsonb #- '{a,null}';select '{"a":[1,{"b":2}]}'::jsonb #- '{a, 1}', jsonb_delete_path('{"a":1}','{b}'), jsonb_delete('{"a":1}',variadic '{a}'), jsonb_delete('{"a":1,"b":2}','a','b');
select abbrev(cidr '10.0.0.0/9'), abbrev(cidr '::/0'), abbrev(cidr '0.0.0.0/0'), abbrev(cidr '2001:db8::/32'), abbrev(cidr '2001:db8:0:1::/64'), abbrev(cidr '::1/128'), abbrev(cidr '::ffff:1.2.3.0/120'), abbrev(cidr '::1.2.3.4/128'), abbrev(cidr '1::/20'), abbrev(cidr '2001:db8:0:0:1:0:0:0/80');
select broadcast(inet '2001:db8::1/64'), hostmask(inet '2001:db8::1/63'), netmask(inet '::/10'), inet '::1' - 5; select inet '::ffff' - inet '::1', inet '::1' - inet '::ffff', inet '255.255.255.255' - inet '0.0.0.0', inet '0.0.0.0' - inet '255.255.255.255'; select inet '::' - inet 'ffff::'; select set_masklen(inet '1.2.3.4', 40); select set_masklen(inet '1.2.3.4', -1), set_masklen(inet '1.2.3.4', -2); select inet '1.2.3.4' & '::1'; select 5 + inet '1.2.3.4'; select inet_merge('1.2.3.4','::1');
select make_interval(years => 1000000000); select make_interval(secs => 'inf'); select make_interval(null), make_interval(1,2,3,4,5,6,7.8), make_interval(hours := 1); select make_interval(foo => 1); select make_interval(secs=>1e300);
create table t(ip inet, p point, j jsonb, d date, ts timestamp, c cidr); insert into t values ('1.2.3.4','(1,2)','{"a":1}','2020-01-01','2020-01-01 10:00','1.2.0.0/16');
explain (verbose, costs off) select ip + 1, host(ip), p + p, j ? 'a', p <-> '(0,0)', (d,d) overlaps (d,d), (ts, interval '1 h') overlaps (ts,ts), ~ ip from t where ip << c and ip <<= '1.2.3.0/24' and j ? 'a' order by p <-> '(0,0)';
select ip = c, ip > c, c = '1.2/16', ip = '1.2.3.4' from t where ip << c;
create view v as select ip + 1 as a, (ts,ts) overlaps (ts,interval '1 h') as o, j ? 'a' as e, make_interval(days=>1) as i, date_eq(d,d) as q from t; \d+ v
select * from v; create index on t (host(ip)); create index on t using gin (j); create index on t (date_eq(d,d)); \d t
select ip+1, ip-ip, host(ip), p+p, p<->p, j-'a', json_typeof('1'), family(ip), network(ip), to_number('1','9'), date_eq(d,d) from t \gdesc
prepare q as select $1 + inet '1.2.3.4', inet '1.2.3.4' - $2, $3 ? 'a'; execute q(1,'1.2.3.3','{"a":1}');
select jsonb_delete('{"a":1}', variadic '{a}'), jsonb_delete('{"a":1}', variadic '{a}'::text[]), jsonb_delete('{"a":1,"b":2}', 'a', 'b');
select ip = c, ip > c, c = '1.2/16', ip = '1.2.3.4' from t where ip << c;
