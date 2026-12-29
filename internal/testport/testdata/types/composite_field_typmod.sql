-- A field of a composite has the length and the precision of its attribute.
create type ct as (v varchar(3), n numeric(5,2)); create table t (v varchar(3), n numeric(5,2), c ct); insert into t values ('abc', 1.5, row('ab',1));
create function p() returns t language plpgsql as 'declare r t; begin return r; end'; create function q() returns ct language plpgsql as 'declare r ct; begin return r; end';
create table w (r t);
select (c).v from t \gdesc
select (r).v from w \gdesc
select (p()).v \gdesc
select (q()).v \gdesc
select (q()).v from t \gdesc
select ((p()).c).v from t \gdesc
select coalesce((c).v, 'abcdef') a, (c).v::varchar(2) b, (c).v::varchar(5) c, (c).v || 'x' d, case when true then (c).v else 'defgh' end e, greatest((c).n, 1.23456) f, array[(c).v] g, (c).n::numeric(4,1) h, (c).n + 1 i, max((c).v) over () j from t \gdesc
select coalesce((c).v, 'abcdef') a, (c).v::varchar(2) b, (c).v::varchar(5) c, (c).v || 'x' d, greatest((c).n, 1.23456) f, array[(c).v, 'defgh'] g, (c).n::numeric(4,1) h, (c).n::numeric(8,4) k from t;
select (c).v from t union select 'abcdefg' order by 1; values ((select (c).v from t)), ('abcdef');
create table u as select (c).v, (c).n from t; insert into u values ('abcd', 1); insert into u values ('abc', 1.239); table u;
create type cc as (c char(3), i interval(2), ts timestamp(1), d varchar(3)[]); create table ccc (x cc); insert into ccc values (row('a','1.23456 s','2020-01-01 10:00:00.26','{ab,abc}'));
select (x).c, (x).i, (x).ts, (x).d, (x).d[1] from ccc \gdesc
select (x).c || '|', (x).i, (x).ts, (x).d, (x).d[1], (x).c = 'a' from ccc;
update ccc set x.c = 'zz', x.d[2] = 'q' returning (x).c || '|', x;
create index on ccc (((x).c)); set enable_seqscan = off; explain (costs off) select * from ccc where (x).c = 'zz'; select (x).d from ccc where (x).c = 'zz'; explain (costs off, verbose) select (x).c::char(5), (x).c::varchar(4) from ccc;
reset enable_seqscan; create function f() returns setof t language sql as 'select * from t'; create function h(out v varchar(3), out n numeric(5,2)) returns setof record language sql as 'select v, n from t';
select (f()).v, (f()).n, (h()).n from t \gdesc
create view fv as select (c).v from t; \d fv
