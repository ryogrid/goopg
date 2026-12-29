-- Values out of line that are kept, and those that something replaces.
create function long(n int, seed int) returns text language sql immutable as
  $$ select string_agg(md5(seed::text || '/' || i::text), '' order by i) from generate_series(1, n) i $$;
create function chunks(t regclass) returns bigint language plpgsql as $$
declare n bigint; begin execute 'select count(distinct chunk_id) from pg_toast.pg_toast_' || t::oid into n; return n; end $$;
-- An unchanged value of a type that has changed since.
create type cq as (a bigint, c bigint, b text);
create table arr (id int primary key, k int check (k >= 0), v cq[], one cq);
insert into arr select i, 0, (select array_agg(row(g, g, md5(g::text))::cq) from generate_series(1, 2000) g), row(1, 2, long(200, i))::cq from generate_series(1, 3) i;
alter table arr alter v set storage external;
insert into arr select 4, 0, v, one from arr where id = 1;
alter type cq drop attribute a;
update arr set k = 1;
insert into arr values (1, 5) on conflict (id) do update set k = excluded.k;
vacuum arr;
select id, k, md5(v::text), md5(one::text) from arr order by id;
select chunks('arr');
create type cn as (a1 int, a2 int, a3 int, a4 int, a5 int, a6 int, a7 int, b text);
create table wide (id int, k int check (k >= 0), v cn[]);
insert into wide select 1, 0, array_agg(row(g, null, g, g, g, g, g, md5(g::text))::cn) from generate_series(1, 2000) g;
alter type cn add attribute a9 int;
update wide set k = 1;
vacuum wide;
select md5(v::text), chunks('wide') from wide;
-- REFRESH MATERIALIZED VIEW CONCURRENTLY
create table src (id int, v text);
insert into src select i, long(200, i) from generate_series(1, 5) i;
create materialized view mv as select * from src;
create unique index on mv (id);
update src set v = long(200, id + 10);
refresh materialized view concurrently mv;
update src set v = long(200, id + 20) where id < 4;
refresh materialized view concurrently mv;
vacuum mv;
select chunks('mv'), (select md5(string_agg(v, '' order by id)) from mv) = (select md5(string_agg(v, '' order by id)) from src) as same;
-- ALTER COLUMN TYPE
create table alt (id int primary key, v text, w text);
insert into alt select i, long(200, i), long(150, i) from generate_series(1, 3) i;
alter table alt alter v type bytea using v::bytea;
vacuum alt;
select chunks('alt');
begin;
alter table alt alter v type text using 'x';
rollback;
select id, md5(v), md5(w) from alt order by id;
alter table alt alter v type text using 'x';
vacuum full alt;
select chunks('alt');
select id, v, md5(w) from alt order by id;
