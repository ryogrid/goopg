-- WITH queries in the DO UPDATE part of INSERT, and names that the lexer looks at behind WITH
create table z(k int primary key, v text); insert into z values (1,'one'),(2,'two');
with aa as (select 1 a, 2 b) insert into z values(1,'insert') on conflict (k) do update set v = (select b||' update' from aa where a = 1 limit 1) returning *;
with aa as (select 1 a, 2 b) insert into z values(1,'insert') on conflict (k) do update set v = ' update' where z.k = (select a from aa) returning *;
with aa as (select 1 a, 2 b) insert into z values(1,(select b||' insert' from aa)) on conflict (k) do update set v = excluded.v||(select b from aa) returning *, (select count(*) from aa);
with aa as (delete from z where k = 2 returning *) insert into z values(1,'i') on conflict (k) do update set v = (select v from aa) returning *;
select * from z; insert into z values (2, 'two');
with s as (select 2 k, 'Green' v), u as (insert into z values(2,'Blue') on conflict (k) do update set (k,v) = (select k, v from s where s.k = z.k) returning k, v)
insert into z values(2,'Red') on conflict (k) do update set (k,v) = (select k, v from u where u.k = z.k) returning k, v;
select * from z order by 1;
with u as (update z set v = 'a' where k = 1 returning k) insert into z values(1,'Red') on conflict (k) do update set v = 'b' returning *;
with u as (update z set v = 'a' where k = 1 returning k) insert into z values(1,'Red') on conflict (k) do update set v = (select k from u) returning *;
select * from z order by 1;
with ordinality as (select 1 as x) select * from ordinality;
with time as (select 1 as x) select * from time;
with recursive ordinality as (select 1 as x) select * from ordinality;
create table foo (with ordinality);
delete from z; insert into z values (1,'one'),(2,'two'); create function tr() returns trigger language plpgsql as $$ begin raise notice '% -> %', old, new; return new; end $$; create trigger tr before update on z for each row execute function tr();
with s as (select 2 k, 'Green' v), u as (insert into z values(2,'Blue') on conflict (k) do update set (k,v) = (select k, v from s where s.k = z.k) returning k, v)
insert into z values(2,'Red') on conflict (k) do update set (k,v) = (select k, v from u where u.k = z.k) returning k, v;
select * from z order by 1;
with u as (update z set v = 'a' returning *) insert into z values(1,'Red') on conflict (k) do update set v = excluded.v where z.v <> (select v from u where k = 1) returning *;
select * from z order by 1;
insert into z values (1,'x'),(1,'y') on conflict (k) do update set v = excluded.v;
with u as (select 1 k) insert into z select 1, 'q' from u on conflict (k) do update set v = (select 'k'||k from u) returning *;
