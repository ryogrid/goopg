-- Policies whose subqueries read other tables, and errors that show stored expressions.
create table r (id int, owner text, n numeric(10,2), gone int, free int); create table o (id int, owner text);
create policy p on o using (owner in (select owner from r where n::numeric(5,1) > 1));
create policy p1 on o as restrictive using (exists (select from r where gone = o.id));
alter table r rename column n to n2; alter table r add column n text;
alter table r drop column free; alter table r drop column gone; alter table r drop column n2;
alter table r alter column n2 type int; alter table r alter column n type varchar;
\restart
alter table r drop column gone; alter table r drop column n;
alter table r drop column gone cascade; select polname from pg_policy;
create table e (k text, v int); create unique index on e (lower(k)) where abs(v) > 0;
insert into e values ('a', 1); insert into e values ('A', 1);
insert into e values ('A', 1) on conflict (lower(k)) where abs(v) > 0 do update set v = 7 returning *;
insert into e values ('A', 1) on conflict (upper(k)) do nothing;
insert into e values ('A', 1) on conflict (lower(nope)) do nothing;
create function f(text) returns text immutable language plpgsql as 'begin return $1; end';
create table e2 (k text, v int); create unique index on e2 (f(k), ((v + 1)));
insert into e2 values ('a', 1); insert into e2 values ('a', 1) on conflict (f(k), (v + 1)) do nothing returning *;
insert into e2 values ('a', 1);
create view ev (kk, vv) as select k, v from e2;
insert into ev values ('a', 1) on conflict (f(kk), (vv + 1)) do update set vv = 5 returning *;
create table pe (a text) partition by list (lower(a)); create table pe1 partition of pe for values in ('x');
insert into pe values ('Q'); create unique index on pe1 (abs(length(a))); insert into pe values ('x'); insert into pe values ('X');
\restart
insert into e values ('A', 1) on conflict (lower(k)) where abs(v) > 0 do update set v = 8 returning *;
insert into e2 values ('a', 5) on conflict (f(k), (v + 1)) do nothing returning *;
insert into pe values ('Q'); insert into pe values ('X');
