-- INSERT ... ON CONFLICT into a view WITH CHECK OPTION
create schema vc; set search_path = vc;
create table q (a int primary key, b int default 1, c text not null default 'c' check (c <> 'bad'), g int generated always as (a * 10) stored);
create view w as select * from q where b <> 1 with check option;
insert into w(a) values (7) on conflict do nothing returning *;
insert into w(a) values (7) on conflict (a) do update set b = 2 returning *;
insert into w(a, b) values (7, 2) on conflict do nothing returning *;
insert into w(a, b) values (7, 1) on conflict do nothing returning *;
insert into w(a, b) values (7, 1) on conflict (a) do update set b = 3 returning *;
insert into w(a, b) values (7, 3) on conflict (a) do update set b = 1 returning *;
insert into w(a, b) values (7, 3) on conflict (a) do update set b = excluded.b - 2;
insert into w(a, b) values (7, 3) on conflict (a) do update set b = 1 where w.b = 99 returning *;
-- NOT NULL and CHECK come before the option of the view
insert into w(a, b, c) values (8, 1, null) on conflict do nothing;
insert into w(a, b, c) values (8, 1, 'bad') on conflict do nothing;
insert into w(a, b, c) values (7, 1, 'x') on conflict (a) do update set b = 1, c = null;
insert into w(a, b, c) values (7, 1, 'x') on conflict (a) do update set b = 1, c = 'bad';
insert into w select i, i % 3 from generate_series(10, 13) i on conflict do nothing;
insert into w select i, 2 from generate_series(6, 9) i on conflict (a) do update set b = w.b + 10 returning a, b, g;
select * from q order by a;
-- another unique index than that of ON CONFLICT
create unique index on q (c, a, b); create table u (a int primary key, b int unique, k int); create view wu as select * from u where k > 0 with check option; insert into u values (1, 1, 1);
insert into wu values (2, 1, 0) on conflict (a) do nothing;
insert into wu values (2, 1, 0) on conflict do nothing;
insert into wu values (2, 2, 0) on conflict (a) do nothing;
insert into wu values (1, 5, 5) on conflict (a) do update set k = 0;
-- a trigger changes the row
create function f() returns trigger language plpgsql as $$ begin new.k := -new.k; return new; end $$;
create trigger t before insert or update on u for each row execute function f();
insert into wu values (3, 3, 5) on conflict do nothing;
insert into wu values (3, 3, -5) on conflict do nothing returning *;
insert into wu values (3, 3, -5) on conflict (a) do update set k = 4;
insert into wu values (3, 3, -5) on conflict (a) do update set k = -4 returning *;
-- partitions
create table p (a int, b int, c text, primary key (a, b)) partition by list (b); create table p1 partition of p for values in (0, 1); create table p2 (c text, b int not null, a int not null); alter table p attach partition p2 for values in (2, 3);
create view v as select c as x, a, b from p where b <> 1 and a < 100 with check option;
insert into v(a, b) values (7, 1) on conflict do nothing;
insert into v(a, b) values (7, 9) on conflict do nothing;
insert into v(a, b) values (700, 9) on conflict do nothing;
insert into v(a, b) values (700, 2) on conflict (a, b) do nothing;
insert into v(a, b) values (7, 2) on conflict (a, b) do nothing returning *;
insert into v(a, b) values (7, 2) on conflict (a, b) do update set a = 700;
insert into v(a, b) values (7, 2) on conflict (a, b) do update set x = 'y' returning *;
-- views over views
create table n (a int primary key, b int);
create view n1 as select * from n where a > 0; create view n2l as select * from n1 where b > 0 with local check option; create view n2c as select * from n1 where b > 0 with cascaded check option;
create view n3 as select * from n2l where a < 50; create view n4 as select * from n2c where a < 50 with local check option;
insert into n2l values (-1, 1) on conflict do nothing;
insert into n2l values (1, -1) on conflict do nothing;
insert into n2c values (-2, 1) on conflict do nothing;
insert into n2c values (1, -1) on conflict do nothing;
insert into n3 values (60, 1) on conflict do nothing;
insert into n3 values (61, -1) on conflict do nothing;
insert into n4 values (62, 1) on conflict do nothing;
insert into n4 values (-3, 1) on conflict do nothing;
insert into n4 values (4, -1) on conflict do nothing;
insert into n4 values (4, 1) on conflict (a) do update set b = -1 returning *;
insert into n4 values (4, 1) on conflict (a) do update set b = -1 returning *;
insert into n4 values (4, 1) on conflict (a) do update set a = 70;
select * from n order by a;
-- a condition with a subquery, and the statement in WITH
create view s as select * from n where a in (select a from q) with check option;
insert into s values (5, 5) on conflict do nothing;
insert into s values (7, 5) on conflict do nothing returning *;
with x as (insert into s values (7, 6), (5, 6) on conflict (a) do update set b = excluded.b returning *) select * from x;
select tableoid::regclass, * from p order by a, b; select * from u order by a; select * from n order by a;
set client_min_messages = warning; drop schema vc cascade;
