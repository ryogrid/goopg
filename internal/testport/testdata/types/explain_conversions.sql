-- EXPLAIN prints the conversions of operands

create table n(o oid, r regclass, c7 char(10), v varchar(5), t text, i int, f8 float8, f4 float4, n numeric, i8 int8, i2 int2, nm name);
\set e 'explain (verbose, costs off) select 1 from n where '
:e o = 'pg_class'::regclass;
:e tableoid = 'pg_class'::regclass;
:e r = 'pg_class'::regclass;
:e r = o;
:e o = 'int4'::regtype;
:e t = 'foo' collate "C";
:e v = 'foo' collate "C";
:e c7 = 'foo' collate "C";
:e t collate "C" < 'foo';
:e t = 'foo'::varchar collate "C";
:e c7 = upper(t);
:e c7 = t;
:e c7 = v;
:e v = c7;
:e t < c7;
:e i * random() < 1;
:e f8 = i;
:e i8 + f8 > n;
:e f4 = i;
:e f4 * i2 > f8;
:e f4 = n;
:e f4 = f8;
:e i8 = i;
:e n / f4 > 2;
:e o = 5;
