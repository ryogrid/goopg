-- P18-168: NULLIF gives its first argument as the operator = takes it, a cidr as inet
create table t(h inet, c cidr, v varchar(5), n name, b char(4), i int2, d date); insert into t values ('10.0.0.1','10.0.0.2','ab','ab','ab',1,'2020-01-31'),(null,'10.0.0.0/8',null,null,null,null,null);
select nullif(network('10.0.0.1'::inet), h), nullif(c, h), nullif(h, c), nullif(c, c), nullif(c, '10.0.0.2'), nullif(c::cidr, null) from t;
select pg_typeof(nullif(c, h)), pg_typeof(nullif(c, c)), pg_typeof(nullif(c, '10.0.0.2')), pg_typeof(nullif(v, 'x')), pg_typeof(nullif(v, v)), pg_typeof(nullif(n, v)), pg_typeof(nullif(n, 'a')), pg_typeof(nullif(b, 'x')), pg_typeof(nullif(b, v)), pg_typeof(nullif(i, 1)), pg_typeof(nullif(d, now()::timestamp)), pg_typeof(nullif(1, 2.5)), pg_typeof(nullif('a', 'b')) from t limit 1;
create view w as select nullif(c, h) as a, nullif(c, c) as b, nullif(v, 'x') as c, nullif(n, v) as d, nullif(b, v) as e from t;
select attname, atttypid::regtype, atttypmod from pg_attribute where attrelid = 'w'::regclass order by attnum;
select * from w;
explain (verbose, costs off) select nullif(c, h) from t;
