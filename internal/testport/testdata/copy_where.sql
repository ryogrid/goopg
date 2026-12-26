\set VERBOSITY default
create table t (a int, b text, g int generated always as (a+1) stored, d int default 7);
create function srf() returns setof int language sql as 'select 1';
create function vol(int) returns bool language plpgsql as $$begin return $1 > 1; end$$;
copy t (a, b) from stdin where a > 1;
1	one
2	two
\N	null
3	three
\.
copy t (a, b) from stdin with (format csv) where b like 't%' and d = 7;
1,one
2,two
3,three
\.
copy t (a, b) from stdin csv where vol(a);
1,one
2,two
\.
copy t (a, b) from stdin where a / 0 = 1;
1	x
\.
select * from t order by 1, 2;
copy t (a) from stdin where g > 1;
copy t (a) from stdin where t is not null;
copy t (a) from stdin where a in (select 1);
copy t (a) from stdin where a = (select 1);
copy t (a) from stdin where exists (select 1);
copy t (a) from stdin where max(a) > 1;
copy t (a) from stdin where row_number() over () > 1;
copy t (a) from stdin where generate_series(1,2) > 1;
copy t (a) from stdin where srf() > 1;
copy t (a) from stdin where grouping(a) > 1;
copy t (a) from stdin where a;
copy t (a) from stdin where nope = 1;
copy t (a) from stdin where x.a = 1;
copy t to stdout where a = 1;
copy t (a) from stdin where false;
1
\.
copy t (a) from stdin where null;
1
\.
create table p (a int, b text) partition by range (a);
create table p1 partition of p for values from (0) to (10);
copy p from stdin where a < 10;
1	a
11	b
\.
copy p from stdin;
2	b
\.
copy p to stdout;
copy p1 to stdout;
copy (select * from p order by 1) to stdout;
create function tr() returns trigger language plpgsql as $$begin raise notice '% %', tg_when, new; return new; end$$;
create trigger tr before insert on t for each row execute function tr();
copy t (a) from stdin where t.a = 5 and t.b is null;
5
6
\.
create view v as select a, b from p;
create function vt() returns trigger language plpgsql as $$begin raise notice 'v %', new; return new; end$$;
create trigger vt instead of insert on v for each row execute function vt();
copy v from stdin where a = 5;
5	x
6	y
\.
create role cr;
grant insert on p to cr;
set role cr;
copy p from stdin;
3	c
\.
copy p from stdin where a = 3;
copy p from stdin where true;
4	c
\.
reset role;
grant select (a) on p to cr;
set role cr;
copy p from stdin where a = 5;
5	c
\.
copy p from stdin where b = 'x';
reset role;
drop owned by cr; drop role cr;
select * from p order by 1;
