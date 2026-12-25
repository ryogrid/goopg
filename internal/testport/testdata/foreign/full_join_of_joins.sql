-- the sides of a full join are numbered as relations of one query
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L, fdw_startup_cost ''1000'')', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(k int, v int); insert into la select i, i%7 from generate_series(1,40) i; create table lb(k int, w int); insert into lb select i, i%5 from generate_series(1,50,3) i;
create foreign table a(k int, v int) server lb options (table_name 'la'); create foreign table b(k int, w int) server lb options (table_name 'lb');
analyze a; analyze b;
\set q 'select x.k, y.w, p.k, q.v from (a x left join b y on x.k = y.k) full join (b p left join a q on p.k = q.k) on x.k = p.k'
explain (verbose, costs off) :q;
\set q 'select s.k, s.w, t.k, t.v from (select x.k, y.w from a x left join b y on x.k = y.k where x.v > 2) s full join (select p.k, q.v from b p left join a q on p.k = q.k where p.w < 4) t on s.k = t.k'
explain (verbose, costs off) :q;
:q order by 1, 3;
