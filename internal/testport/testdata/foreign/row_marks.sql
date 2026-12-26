-- the columns of row marks below LockRows: of tables in FROM, and of an IN whose rows are made unique
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table foo (f1 int, f2 int); create table bar(f1 int, f2 int);
create table loct1 (f1 int, f2 int, f3 int); create table loct2 (f1 int, f2 int, f3 int); create table loct4 (f1 int, f2 int, f3 int);
create foreign table foo2 (f3 int) inherits (foo) server lb options (table_name 'loct1');
create foreign table bar2 (f3 int) inherits (bar) server lb options (table_name 'loct2');
insert into foo values(1,1),(3,3); insert into bar select i,i from generate_series(1,6) i; insert into loct1 values (2,2,2),(4,4,4); insert into loct2 values(7,7,7); insert into loct4 values (5,5,5);
create foreign table foo2f (f3 int) inherits (foo2) server lb options (table_name 'loct4');
analyze foo; analyze bar; analyze foo2; analyze bar2; analyze foo2f;
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo2) for share;
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo) for share;
explain (verbose, costs off) select bar.f2 from bar, foo2 where bar.f1 = foo2.f1 for update of bar;
insert into loct1 select 2,2,2 from generate_series(1,300); insert into bar select i,i from generate_series(1,4000) i; analyze bar; analyze foo2; explain (verbose, costs off) select * from bar where f1 in (select f1 from foo2) for share;
drop foreign table foo2f;
create table foo2l (f3 int) inherits (foo2); insert into foo2l select 6,6,6 from generate_series(1,300); analyze foo2l; analyze foo2;
explain (verbose, costs off) select * from bar where f1 in (select f1 from foo2) for share;
select * from bar where f1 in (select f1 from foo2) order by 1 for share;
explain (verbose, costs off) select bar.f2 from bar, foo2 where bar.f1 = foo2.f1 for update of bar;
explain (verbose, costs off) select bar.f2, foo2 from bar, foo2 where bar.f1 = foo2.f1 and foo2.f2 > 1 for update;
create table lt(a int primary key, b int); insert into lt select i, i from generate_series(1,100) i; analyze lt;
explain (verbose, costs off) select ctid, * from lt for update;
explain (verbose, costs off) select lt.ctid, lt, bar.f1 from lt, bar where lt.a = bar.f1 for update of lt;
explain (verbose, costs off) select bar2 from bar2, lt where bar2.f1 = lt.a for update;
