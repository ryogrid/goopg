-- arguments of EXECUTE, and bpchar parameters
set timezone='Asia/Tokyo';
create table z(id int, f float8, g float4, t text, c char(5), vc varchar, tz timestamptz, ts timestamp, d date, i int); insert into z values (1,1.1,1.1,'a7','a7','a7','2020-01-05 12:00','2020-01-05 12:00','2020-01-05',3);

prepare a(float8) as select f = $1, g = $1, $1 from z; execute a(1.1::float4); execute a(1.1); execute a(1.1::numeric); execute a(1+1); execute a(1.1::float4+1); execute a('1.1'); execute a(null); execute a(-1.1::float4); execute a(true);
prepare b(float4) as select f = $1, g = $1, $1 from z; execute b(1.1::float8); execute b(1.1);
prepare c(timestamp) as select ts = $1, tz = $1, $1 from z; execute c('2020-01-05 03:00+00'::timestamptz); execute c('2020-01-05 03:00+00'); execute c(date '2020-01-05');
prepare e(timestamptz) as select tz = $1, ts = $1, $1 from z; execute e('2020-01-05 12:00'::timestamp); execute e(date '2020-01-05'); execute e('2020-01-05 03:00+00');
prepare f(bpchar) as select t = $1, c = $1, vc = $1, $1 = 'a7', $1 = 'a7 '::text, octet_length($1), length($1), $1 || 'x', $1 in ('a7'), t in ($1, 'x'), $1 like 'a7' from z; execute f('a7 '); execute f('a7'); execute f('');
prepare g(text) as select t = $1, c = $1, vc = $1, $1 = 'a7' from z; execute g('a7 '); execute g('a7 '::bpchar); execute g('a7'::char(5));
prepare h(char(5)) as select t = $1, c = $1, octet_length($1) from z; execute h('a7 ');
prepare j(bpchar) as select id from z where t = $1; execute j('a7 '); prepare j2(bpchar) as select id from z where c = $1; execute j2('a7 ');
prepare k(int) as select $1, i = $1 from z; execute k(3.4); execute k(2.5::float8); execute k(3.5::numeric); execute k('3'); execute k(3::bigint); execute k(length('abc')); execute k((select 3)); execute k(sum(3)); execute k('a'::text); execute k(id);
prepare m(varchar(3)) as select $1; execute m('abcdef'); execute m('abc  '::char(5)); prepare n(numeric) as select $1; execute n(1.1::float4); execute n(1.10); execute n(2);
prepare l(bpchar[]) as select t = any($1), c = any($1) from z; execute l('{"a7 "}'); execute l(array['a7 ']);
create table ea(x) as execute k(2+1); select * from ea;
select id from z where c = any(array['a7 ']); select id from z where c = any(array['a7 ','a8 ']::bpchar[]); select id from z where c = any(array['a7 ']::text[]); select id from z where c = any(array['a7','a8 ']); select id from z where c in ('a7 ','a8 ');  select id from z where c = any('{"a7 "}'); select id from z where c = any(array['a7 ', c]); select id from z where c <> all(array['a7 ','a8']);
select id from z where t = any(array['a7 ']::bpchar[]); select id from z where t = any(array['a7 '::bpchar]);
execute k(-3); execute a(-1.1::float4); prepare q as select $1::int + 1; execute q(1); execute q(1.6);
-- the cast of an argument has to be one of assignment
prepare w1(text, int, float, boolean, smallint) as select $1, $2, $3, $4, $5;
execute w1(5::smallint, 10.5::float, false, 4::bigint, 'bytea');
execute w1('a', 5::smallint, 10.5::float, false, 4::bigint);
prepare w2(int) as select $1; execute w2('x'); execute w2(true); execute w2('1'::text); execute w2(1.5);
prepare w3(int[]) as select $1; execute w3('{1,x}'); execute w3(1); execute w3(array['1']);
prepare w4(boolean) as select $1; execute w4(1); execute w4('q'); execute w4('t'::text);
prepare w5(date) as select $1; execute w5(timestamp '2020-02-02 10:00');
prepare w6(float8[]) as select $1; select parameter_types from pg_prepared_statements where name = 'w6';
