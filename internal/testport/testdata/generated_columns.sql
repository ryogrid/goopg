-- Every statement that stores a row computes the generated columns.
create function twice(x int) returns int language sql immutable as 'select x * 2';
create type mood as enum ('sad', 'ok', 'happy');
create domain posint as int check (value > 0);
create domain ints as int[];
create domain fewints as ints check (cardinality(value) < 4);
create domain cents as numeric(6,2)[];

create table g (
  id int primary key, a int, t text, d date, j jsonb,
  s_case text generated always as (case when a > 0 then upper(t) when a < 0 then lower(t) else 'zero' end) stored,
  s_cast char(6) generated always as (a) stored,
  s_num numeric(8,2) generated always as (sqrt(abs(a))) stored,
  s_date date generated always as (d + a) stored,
  s_json text generated always as (j ->> 'k') stored,
  s_has bool generated always as (j @> '{"k": "v"}') stored,
  s_fn int generated always as (twice(a) + length(t)) stored,
  s_dom posint generated always as (a + 100) stored,
  s_arr ints generated always as (array[a, a + 1]) stored,
  v int generated always as (a % 7) virtual);

insert into g (id, a, t, d, j) values (1, 5, 'Abc', '2024-02-28', '{"k": "v", "l": 1}'), (2, -3, 'Abc', '2024-03-02', '{"k": 2}'), (3, 0, null, null, null);
insert into g (id, a, t) select i, i * 10, 'row ' || i from generate_series(4, 6) i;
insert into g (id, a, t) values (7, -100, 'x');
insert into g (id, a, t) values (7, 1000000, 'x');
insert into g (id, a, t, s_fn) values (7, 1, 'x', 4);
insert into g (id, a, t, s_fn) values (7, 1, 'x', default) returning id, s_case, s_fn, s_arr, v;
select * from g order by id;

update g set a = a + 1 where id < 4 returning id, a, s_case, s_cast, s_num, s_date, s_fn, s_dom, s_arr, v;
update g set t = 'New' where id = 4 returning *;
update g set j = '{"k": "v"}', d = '2020-01-01' where id = 5 returning *;
update g set a = -200 where id = 6;
update g set s_fn = 1 where id = 6;
update g set s_fn = default where id = 6 returning s_fn;
update g set a = s.x from (values (4, 44), (5, 55)) s(i, x) where id = s.i;
select * from g order by id;

insert into g (id, a, t) values (1, 77, 'conflict') on conflict (id) do update set a = excluded.a, t = excluded.s_case returning *;
insert into g (id, a, t) values (1, 8, 'q') on conflict (id) do update set a = g.s_fn returning id, a, s_fn, s_arr;

merge into g using (values (2, 21), (8, 81), (3, 31)) s(i, x) on g.id = s.i
  when matched and s.i = 3 then delete
  when matched then update set a = s.x, t = 'merged'
  when not matched then insert (id, a, t) values (s.i, s.x, 'Fresh');
select * from g order by id;
copy g (id, a, t, d, j) from stdin;
20	9	Copied	2024-01-31	{"k": "v"}
21	-9	Copied	\N	\N
\.
copy g (id, a, t) from stdin with (format csv);
22,-100,x
\.
select * from g where id >= 20 order by id;

prepare ins (int, int, text) as insert into g (id, a, t) values ($1, $2, $3) returning s_case, s_cast, s_fn, s_arr;
execute ins (30, 3, 'Pre');
execute ins (31, -4, 'Pre');
do $$ begin for i in 40..42 loop insert into g (id, a, t) values (i, i, 'Do'); update g set a = a + 1 where id = i; end loop; end $$;
select id, s_case, s_fn, s_arr from g where id >= 30 order by id;

-- A BEFORE trigger changes the inputs; it sees no generated value.
create table tr (id int, a int, b text, g text generated always as (b || ':' || a * 2) stored, h int generated always as (a + 1) stored);
create function change() returns trigger language plpgsql as $$ begin raise notice '% g=% h=%', tg_op, new.g, new.h; new.a := new.a + 1; new.b := coalesce(new.b, 'none'); new.h := 1000; return new; end $$;
create trigger change before insert or update on tr for each row execute function change();
insert into tr (id, a, b) values (1, 1, 'x'), (2, 2, null);
copy tr (id, a) from stdin;
3	3
\.
update tr set a = 10 where id = 1;
merge into tr using (values (2), (4)) s(i) on tr.id = s.i when matched then update set b = 'm' when not matched then insert (id, a) values (s.i, 40);
select * from tr order by id;

-- Partitions with other column orders and expressions of their own.
create table p (k int, a int, b text, g text generated always as (b || a) stored) partition by list (k);
create table p1 partition of p for values in (1);
create table p2 (b text, junk int, g text generated always as (b || a || '!') stored, k int, a int);
alter table p2 drop column junk;
alter table p attach partition p2 for values in (2);
insert into p (k, a, b) values (1, 1, 'one'), (2, 2, 'two');
insert into p2 (k, a, b) values (2, 3, 'three');
copy p (k, a, b) from stdin;
1	4	four
2	5	five
\.
update p set a = a + 10;
select tableoid::regclass, * from p order by a;
update p set k = 3 - k where a in (11, 12);
select tableoid::regclass, * from p order by a;
merge into p using (values (1, 14, 'M'), (2, 20, 'N')) s(k, a, b) on p.k = s.k and p.a = s.a
  when matched then update set b = s.b when not matched then insert (k, a, b) values (s.k, s.a, s.b);
select tableoid::regclass, * from p order by a;

-- Columns of a domain over an array type.
create table da (id int, i ints default '{8}', f fewints default array[9], c cents, p posint[]);
insert into da values (1, '{1,2}', '{3}', '{1.234,NULL}', '{5}');
insert into da values (2, array[1, 2], array[3], array[1.235, 2], array[7]);
insert into da (id) values (3);
insert into da (id, f) values (4, array[1, 2, 3, 4]);
insert into da (id, f) select 4, array[1, 2, 3, 4];
insert into da (id, p) select 4, array[1, -2];
insert into da (id, i) select 5, array_agg(id order by id) from da;
copy da (id, i, c) from stdin;
6	{6,NULL}	{9.999}
\.
update da set i = i || 7, f = array_append(f, null) where id < 3;
update da set f = f || f || f || f where id = 1;
select * from da order by id;
select i[1] + 1, f[1], c[1] * 2 from da order by id;
select attname, atttypid::regtype, attlen, attbyval, attalign, attstorage from pg_attribute where attrelid = 'da'::regclass and attnum > 0 order by attnum;
