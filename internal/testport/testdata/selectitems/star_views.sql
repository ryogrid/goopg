-- Column names and definitions of views with a star.
create temp table k(x int, y int); insert into k values (1,5);
create temp view v1 as select k.*, generate_series(1,2) as g from k;
select * from v1;
select attname, format_type(atttypid,atttypmod) from pg_attribute where attrelid='v1'::regclass and attnum>0 order by attnum;
create temp view v2 as select 1 as o, * from k;
select attname from pg_attribute where attrelid='v2'::regclass and attnum>0 order by attnum;
select pg_get_viewdef('v2'::regclass);
create temp view v3 as select k.*, k.x as z, k.x+1 from k;
select attname from pg_attribute where attrelid='v3'::regclass and attnum>0 order by attnum;
create temp view v4(a,b) as select k.*, k.x as z from k;
select attname from pg_attribute where attrelid='v4'::regclass and attnum>0 order by attnum;
select * from v4;
select pg_get_viewdef('v4'::regclass);
create temp table t1 as select k.*, generate_series(1,2) as g from k;
select attname, format_type(atttypid,atttypmod) from pg_attribute where attrelid='t1'::regclass and attnum>0 order by attnum;
