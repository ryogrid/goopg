-- a comparison with a text column of a subquery, a view or a WITH query is sent to the server, if the column has the default collation
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table la(id int, s text, c text collate "C"); insert into la values (1,'a','a'),(2,'b','b'),(3,null,'c'),(4,'c',null);
create table lb(id int, s text); insert into lb values (1,'a'),(2,'a'),(3,'c'),(4,null);
create table lt(id int, s text); insert into lt select id, s from la;
create table ln(id int, n name); insert into ln values (1,'a'),(2,'b');
analyze la; analyze lb; analyze lt; analyze ln;
create foreign table b(id int, s text) server lb options (table_name 'lb');
create foreign table f(id int, s text) server lb options (table_name 'lt');
analyze b; analyze f;
create function remote_sql(q text) returns setof text language plpgsql as $$
declare l text; begin for l in execute 'explain (verbose, costs off) ' || q loop if l like '%Remote SQL%' then return next trim(l); end if; end loop; end $$;
create view v as select id, max(s) as s from lt group by id;
select * from remote_sql($q$select t.id, (select count(*) from b x where x.s = t.s) from v t$q$);
select t.id, (select count(*) from b x where x.s = t.s) from v t order by 1;
select * from remote_sql($q$select t.id from (select id, s from lt offset 0) t where exists (select 1 from b x where x.s = t.s offset 0)$q$);
select t.id from (select id, s from lt offset 0) t where exists (select 1 from b x where x.s = t.s offset 0) order by 1;
select * from remote_sql($q$select t.id, x.id from (select id, s || '' as s from f offset 0) t, lateral (select x.id from b x where x.s = t.s offset 0) x$q$);
select t.id, x.id from (select id, s || '' as s from f offset 0) t, lateral (select x.id from b x where x.s = t.s offset 0) x order by 1;
select * from remote_sql($q$with t as materialized (select id, min(s) as s from lt group by id) select t.id, (select count(*) from b x where x.s = t.s) from t$q$);
with t as materialized (select id, min(s) as s from lt group by id) select t.id, (select count(*) from b x where x.s = t.s) from t order by 1;
select * from remote_sql($q$select t.s, (select count(*) from b x where x.s = t.s) from (values ('a'), ('c'::text)) t(s)$q$);
select t.s, (select count(*) from b x where x.s = t.s) from (values ('a'), ('c'::text)) t(s) order by 1;
select * from remote_sql($q$select t.s, (select count(*) from b x where x.s = t.s) from unnest(array['a','c']) t(s)$q$);
select t.s, (select count(*) from b x where x.s = t.s) from unnest(array['a','c']) t(s) order by 1;
select * from remote_sql($q$select t.id, (select count(*) from b x where x.s = t.s) from (select id, c as s from la offset 0) t$q$);
select t.id, (select count(*) from b x where x.s = t.s) from (select id, c as s from la offset 0) t order by 1;
select * from remote_sql($q$select t.id, (select count(*) from b x where x.s = t.s) from (select id, s collate "C" as s from lt offset 0) t$q$);
select t.id, (select count(*) from b x where x.s = t.s) from (select id, s collate "C" as s from lt offset 0) t order by 1;
select * from remote_sql($q$select t.id, (select count(*) from b x where x.s = t.s) from (select id, n::text as s from ln offset 0) t$q$);
select t.id, (select count(*) from b x where x.s = t.s) from (select id, n::text as s from ln offset 0) t order by 1;
select * from remote_sql($q$select t.s, (select count(*) from b x where x.s = t.s) from unnest(array['a' collate "C",'c']) t(s)$q$);
select t.s, (select count(*) from b x where x.s = t.s) from unnest(array['a' collate "C",'c']) t(s) order by 1;
