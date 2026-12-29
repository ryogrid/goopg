-- A cast to the type that the operand has is no cast
create table t(id int, v varchar(5), n numeric(6,2), ts timestamp(2), c char(3), t text); insert into t values (1, 'abc', 1.5, '2020-01-01 01:02:03.456', 'x', 'q');
select id::int, v::varchar, n::numeric, ts::timestamp, c::bpchar, c::char, (id + 1)::int, count(*)::bigint, abs(id)::int, lower(t)::text, lower(t)::varchar from t group by id, v, n, ts, c, t \gdesc
select id::int, v::varchar, n::numeric, ts::timestamp, c::bpchar, c::char, (id + 1)::int, abs(id)::int, lower(t)::text from t; select id::int from t group by id; select id::int from t group by id::int; select id from t group by id::int; select id::int, count(*) from t group by 1 having id::int > 0; select distinct id::int from t order by id::int; select sum(id)::bigint, sum(id::int) from t; create view vw as select id::int, (id + 1)::int as x, n::numeric, v::varchar from t where id::int = 1; select pg_get_viewdef('vw'); \d vw
create table t2 as select n::numeric, v::varchar, c::bpchar from t; \d t2
explain (costs off, verbose) select id::int, n::numeric(6,2), n::numeric(5,1), v::varchar(5) from t where id::int = 1 order by id; prepare p(int) as select $1::int, id::int + $1::int from t; execute p(3); select a::int[] from (select array[1,2]) s(a); select (select t.id::int) from t; select row(id::int, n::numeric) from t;
create table w(id int, c text, b bigint); insert into w select g, 'x' || g, g from generate_series(1, 5000) g; create index i2 on w(id); create index i3 on w (b); analyze w; vacuum w; set enable_seqscan = off; set enable_bitmapscan = off;
explain (costs off) select id from w where id::int = 60;
explain (costs off) select id from w where id::int4 = 60;
explain (costs off) select b from w where b::int8 = 60 order by b::bigint;
explain (costs off) select c::text from w where c::text = '1';
explain (costs off) select * from w x join w y on x.id::int = y.id where x.b < 3;
