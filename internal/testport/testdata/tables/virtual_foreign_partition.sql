-- virtual_through_parent.sql for a foreign partition, whose scan computes the column.
create extension postgres_fdw;
do $$ begin
execute format('create server lb foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database());
execute format('create user mapping for current_user server lb options (user %L)', current_user);
end $$;
create table r1(a int, b int); create table r2(a int, b int);
create table p(a int, b int, v int generated always as (a+b) virtual, w numeric(6,2) generated always as (b/3.0) virtual) partition by list(a);
create table p1 partition of p for values in (1);
create foreign table f2 partition of p (v with options generated always as (a*100) virtual) for values in (2) server lb options (table_name 'r2');
insert into p(a,b) values (1,1); insert into r2 values (2,2);
select * from p order by a; select * from f2;
select a from p where v = 4; select a from p where v = 200; select a from f2 where v = 200; select a, w from p where w = 0.67; select a from f2 where w = 0.67;
select sum(v) from p; select v from p order by v desc limit 1;
select x.a from f2 x join f2 y on x.w = y.w;
update p set b = b + 1 where v = 4 returning a, b, v;
update p set b = b + 1 where v = 200 returning a, b, v;
update f2 set b = b + 1 where v = 200 returning a, b, v;
insert into r2 values (2, 50); select * from p order by b;
delete from p where v = 200; delete from p where v = 52 returning *; delete from p returning v;
