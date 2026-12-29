-- Long values of composite, range and enum types, and of domains over them.
create type mood as enum ('sad', 'ok', 'happy');
create type pair as (a int, b text);
create type outerp as (p pair, r text[], m mood);
create type textrange as range (subtype = text);
create domain dpair as pair check ((value).a > 0);
create table ut (id int primary key, p pair, o outerp, ps pair[], r textrange, ms mood[], d dpair, mr int4multirange);
create function long(n int) returns text language sql immutable as $$ select string_agg(md5(i::text), '') from generate_series(1, n) i $$;
insert into ut select g, row(g, long(300 + g))::pair, row(row(g, long(200)), array[long(100), null, 'x'], 'ok')::outerp,
  (select array_agg(row(i, md5(i::text))::pair) from generate_series(1, 400) i), textrange('a' || long(200), 'b' || long(200)),
  (select array_agg((array['sad','ok','happy'])[i % 3 + 1]::mood) from generate_series(1, 3000 * g) i), row(g, long(250))::pair,
  (select range_agg(int4range(i * 10, i * 10 + 5)) from generate_series(1, 900) i) from generate_series(1, 3) g;
insert into ut values (4, row(1, repeat('x', 50000)), null, null, 'empty', '{}', row(1, repeat('y', 3000)), '{}');
\d ut
select id, md5(p::text), md5(o::text), md5(ps::text), md5(r::text), md5(ms::text), md5(d::text), md5(mr::text) from ut order by id;
select id, (p).a, length((p).b), length(((o).p).b), ((o).r)[3], (o).m, cardinality(ps), (ps[400]).a, length(lower(r)), ms[2999], length((d).b), upper(mr) from ut order by id;
select id, pg_column_compression(p), pg_column_compression(ms), pg_column_compression(d), pg_column_size(p) < 1000 from ut order by id;
select count(distinct chunk_id) from (select pg_column_toast_chunk_id(p) as chunk_id from ut union all select pg_column_toast_chunk_id(ps) from ut union all select pg_column_toast_chunk_id(r) from ut) x;
-- An UPDATE keeps what it does not change; a new value takes the place of the old one.
create temp table was as select id, pg_column_toast_chunk_id(p) as p, pg_column_toast_chunk_id(ps) as ps from ut;
update ut set p.a = 77 where id = 2;
update ut set d = row(9, long(260)) where id = 3;
select u.id, pg_column_toast_chunk_id(u.p) = w.p as p, pg_column_toast_chunk_id(u.ps) = w.ps as ps from ut u join was w using (id) order by id;
select id, (p).a, md5((p).b), (d).a, length((d).b) from ut order by id;
-- Comparison, sorting, joins and grouping read the values.
select count(*) from ut x join ut y on x.p = y.p;
select id from ut order by p desc, id;
select count(*) from (select distinct o, ps, r from ut) x;
select a.id, b.id from ut a join ut b on a.r && b.r order by 1, 2;
select u.id, pg_column_compression(u.ms), pg_column_size(u.r) from ut u join was w using (id) order by id;
-- A label and an attribute change after the values were stored.
alter type mood rename value 'ok' to 'fine';
alter type pair add attribute c int;
select id, (o).m, ms[2], (p).c, length((p).b) from ut order by id;
update ut set d = row(0, long(200), 1) where id = 1;
insert into ut (id, ps) select 5, ps from ut where id = 1;
create table ut2 as select * from ut;
select (select md5(string_agg(x::text, ',' order by id)) from ut x) = (select md5(string_agg(x::text, ',' order by id)) from ut2 x);
delete from ut where id < 3;
vacuum ut;
select id, md5(ps::text), md5(d::text) from ut order by id;
vacuum full ut;
select id, md5(ps::text), md5(d::text) from ut order by id;
