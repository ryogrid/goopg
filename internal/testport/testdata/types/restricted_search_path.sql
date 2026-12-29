-- Maintenance work runs functions with the search path pg_catalog, pg_temp, but
-- finds what the expressions themselves name.
create function plus1(int) returns int language sql immutable as 'select $1 + 1';
create function hidden(int) returns int language plpgsql immutable as 'begin return plus1($1); end';
create function qualified(int) returns int language plpgsql immutable as 'begin return public.plus1($1); end';
create function path(int) returns text language plpgsql immutable as 'begin return current_setting(''search_path''); end';
create type mood as enum ('sad', 'ok');
create function same(int, int) returns boolean language sql immutable as 'select $1 = $2';
create operator === (leftarg = int, rightarg = int, function = same);
\c
create table t (a int, b text); insert into t values (1, 'ok'), (2, 'sad');
create index on t (hidden(a)); create unique index on t (hidden(a)); create index concurrently on t (hidden(a)); create index on t (a) where hidden(a) > 0;
create index t_path on t (path(a)); select count(*) from t where path(a) = 'pg_catalog, pg_temp'; set enable_seqscan = off; select path(a), a from t order by path(a), a; reset enable_seqscan;
create index on t (qualified(a)); create index on t (plus1(a)); create index on t ((a === 1)); create index on t ((case when a === 1 then 'ok'::mood end));
reindex table t; vacuum full t; cluster t using t_path; analyze t; vacuum analyze t; select * from t order by a;
set search_path = public, pg_catalog; create index on t (hidden(a)); show search_path; reset search_path;
create table e (a int); create index e_hidden on e (hidden(a)); insert into e values (1);
reindex index e_hidden; reindex table e; vacuum full e; cluster e using e_hidden; analyze e; vacuum e; select * from e;
begin; set local search_path = public; reindex index t_path; show search_path; savepoint s; reindex table e; rollback to s; show search_path; commit; show search_path;
create materialized view m1 as select hidden(a) h from t; create materialized view m2 as select path(a) p, plus1(a), a === 1 o, 'ok'::mood m from t; select * from m2;
refresh materialized view m2; select * from m2; create unique index on m2 (plus1); refresh materialized view concurrently m2; select * from m2;
create materialized view m3 as select hidden(a) h from t with no data; refresh materialized view m3; select * from m3;
alter table t add check (hidden(a) > 0); alter table t add g int generated always as (hidden(a)) stored; select a, g from t order by a; alter table t alter a type bigint using hidden(a);
