-- the whole row of a relation without columns
select row() as a, row() is null as b, row() is not null as c;
select q, q is null, q::text from (select) q;
create schema rn; set search_path=rn; create table z(); insert into z default values; insert into z default values;
select q from z q; select q::text, count(*) from z q group by 1; select q from (select from z) q; select q from (select from z offset 0) q; select count(q), count(*) from (select from z) q;
select array_agg(q) from z q; select row_to_json(q) from z q; select to_jsonb(q) from (select) q;
set client_min_messages=warning; drop schema rn cascade;
