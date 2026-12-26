-- A built-in function in stored expressions beside a user's function of its name.
create table ad (a text, b text generated always as (lower(a)) stored, check (upper(a) <> lower(a)));
create function public.upper(text) returns text language sql as 'select ''mine''';
\restart
\d ad
insert into ad values ('x') returning *;
set search_path = public, pg_catalog;
\d ad
insert into ad values ('y') returning *;
set search_path = pg_catalog, public;
\d ad
drop table ad;
drop function public.upper(text);
