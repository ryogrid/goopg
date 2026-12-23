set datestyle to iso;
create table p (id int, d date, v text, g int generated always as (id*2) stored) partition by range (d);
create table p1 partition of p for values from ('2024-01-01') to ('2024-02-01');
create table p2 (v text, id int, d date, g int generated always as (id*3) stored);
alter table p attach partition p2 for values from ('2024-02-01') to ('2024-03-01');
create table pl partition of p for values from ('2024-05-01') to ('2024-07-01') partition by list (v);
create table pla partition of pl for values in ('a', null);
create table pld partition of pl default;
create unique index on p1 (d, id);
create unique index on p2 (d, id);
insert into p (id,d,v) values (1,'2024-01-15','x'),(2,'2024-02-15','y'),(3,'2024-05-15','a'),(4,'2024-06-15','zz'),(5,'2024-06-16',null) returning tableoid::regclass, *;
insert into p (id,d,v) values (9,'2024-04-15','x');
insert into p (id,d,v) values (9,null,'x');
insert into p1 (id,d,v) values (9,'2024-02-15','x');
insert into pla (id,d,v) values (9,'2024-05-15','b');
insert into pla (id,d,v) values (9,'2024-03-15','a');
insert into pld (id,d,v) values (9,'2024-05-15','a');
insert into pl (id,d,v) values (9,'2024-01-15','a');
update p set d = d + 31 where id = 1 returning tableoid::regclass, *;
update p set d = d + 31 where id = 1;
update p2 set d = d - 31 where id = 2;
update p2 set d = d + 1 where id = 2 returning tableoid::regclass, *;
update pl set d = '2024-01-01' where id = 3;
update pl set v = 'q' where id = 3 returning tableoid::regclass, *;
update pla set v = 'q' where id = 5;
update pld set v = 'a' where id = 4;
update p set v = v || '1' returning tableoid::regclass, *;
select tableoid::regclass, * from p order by id;
insert into p2 (id,d,v) values (1,'2024-02-15','up') on conflict (d,id) do update set v = excluded.v returning tableoid::regclass, *;
insert into p2 (id,d,v) values (2,'2024-02-16','up') on conflict (d,id) do update set v = excluded.v || excluded.g returning tableoid::regclass, *;
insert into p2 (id,d,v) values (2,'2024-02-16','up') on conflict (d,id) do update set d = '2024-01-02' returning tableoid::regclass, *;
insert into p2 (id,d,v) values (2,'2024-02-16','up') on conflict (d,id) do nothing;
insert into p (id,d,v) values (2,'2024-04-16','up') on conflict (d,id) do nothing;
insert into p1 (id,d,v) values (2,'2024-02-16','up') on conflict (d,id) do nothing;
insert into p1 (id,d,v) values (7,'2024-01-16','up') on conflict (d,id) do update set d = '2024-02-02';
insert into p1 (id,d,v) values (7,'2024-01-16','up') on conflict (d,id) do update set d = '2024-02-02';
insert into p1 (id,d,v) values (7,'2024-01-16','up') on conflict (d,id) do update set d = '2024-01-17' returning *;
merge into p using (values (1,'2024-01-20'::date),(7,'2024-06-20'),(20,'2024-05-20')) s(id,d) on p.id = s.id when matched then update set d = s.d when not matched then insert (id,d,v) values (s.id, s.d, 'a') returning merge_action(), p.tableoid::regclass, p.*;
merge into p using (values (1,'2024-04-20'::date)) s(id,d) on p.id = s.id when matched then update set d = s.d;
merge into p using (values (99,'2024-04-20'::date)) s(id,d) on p.id = s.id when not matched then insert (id,d) values (s.id, s.d);
merge into p1 using (values (1,'2024-02-20'::date)) s(id,d) on p1.id = s.id when matched then update set d = s.d;
merge into p1 using (values (98,'2024-02-20'::date)) s(id,d) on p1.id = s.id when not matched then insert (id,d) values (s.id, s.d);
merge into pl using (values (98,'2024-02-20'::date)) s(id,d) on pl.id = s.id when not matched then insert (id,d) values (s.id, s.d);
copy p (id,d,v) from stdin;
30	2024-01-05	c
31	2024-05-05	a
32	2024-05-05	b
\.
copy p (id,d,v) from stdin;
33	2024-01-05	c
34	2024-04-05	a
\.
copy p1 (id,d,v) from stdin;
35	2024-04-05	a
\.
copy pla (id,d,v) from stdin;
35	2024-05-05	z
\.
copy pl (id,d,v) from stdin;
35	2024-02-05	z
\.
select tableoid::regclass, * from p order by id, d;
create function tr() returns trigger language plpgsql as $$begin raise notice '% % % % %', tg_name, tg_when, tg_op, new, tg_table_name; new.d := new.d + 40; return new; end$$;
create trigger t1 before insert or update on p1 for each row execute function tr();
insert into p (id,d,v) values (40,'2024-01-15','x');
insert into p1 (id,d,v) values (40,'2024-01-15','x');
update p set v = 'k' where id = 30;
update p1 set v = 'k' where id = 30;
delete from p where d > '2024-05-10' returning tableoid::regclass, *;
select tableoid::regclass, * from p order by id, d;
create table n (k numeric, t text) partition by list (k);
create table n1 partition of n for values in (1.0, 2.50);
create table nd partition of n default;
insert into n values (1,'a'),(2.5,'b'),(1.00,'c'),(3,'d'),(null,'e');
update n set k = k + 1.5 where k = 1;
update nd set k = 1 where k = 3;
update nd set k = 4 where k = 3;
select tableoid::regclass, * from n order by k, t;
create table nd2 partition of n for values in (4);
create table nd3 partition of n for values in (5.0);
insert into n values (5,'z') returning tableoid::regclass;
create table fk_p (a date primary key) partition by range (a);
create table fk_p1 partition of fk_p for values from ('2024-01-01') to ('2024-02-01');
create table fk_p2 partition of fk_p for values from ('2024-02-01') to ('2024-03-01');
create table fk_c (a date references fk_p on update cascade on delete cascade) partition by hash (a);
create table fk_c0 partition of fk_c for values with (modulus 2, remainder 0);
create table fk_c1 partition of fk_c for values with (modulus 2, remainder 1);
insert into fk_p values ('2024-01-10'),('2024-02-10'),('2024-01-11');
insert into fk_c values ('2024-01-10'),('2024-02-10'),('2024-01-11');
insert into fk_c values ('2024-01-12');
update fk_p set a = a + 31 where a < '2024-01-11';
update fk_p set a = a + 31 where a = '2024-01-11';
delete from fk_p where a = '2024-01-11';
delete from fk_p where a < '2024-02-11';
select tableoid::regclass, * from fk_c order by 2;
select tableoid::regclass, * from fk_p order by 2;
prepare ins(int, date) as insert into p2 (id, d) values ($1, $2) returning d;
execute ins(50, '2024-02-20');
execute ins(50, '2024-03-20');
set enable_partition_pruning = off;
update p set d = d where id = 50 returning tableoid::regclass, d;

create table u (id int, d date, v text, g int generated always as (id*2) stored, unique (d, id)) partition by range (d);
create table u1 partition of u for values from ('2024-01-01') to ('2024-02-01');
create table u2 (v text, id int, d date, g int generated always as (id*3) stored, unique (d, id));
alter table u attach partition u2 for values from ('2024-02-01') to ('2024-03-01');
insert into u (id,d,v) values (1,'2024-01-15','x'),(2,'2024-02-15','y');
insert into u (id,d,v) values (1,'2024-01-15','up') on conflict (d,id) do update set v = excluded.v returning tableoid::regclass, *;
insert into u (id,d,v) values (2,'2024-02-15','up') on conflict (d,id) do update set v = excluded.v || excluded.g returning tableoid::regclass, *;
insert into u (id,d,v) values (2,'2024-02-15','up') on conflict (d,id) do update set d = '2024-01-02' returning tableoid::regclass, *;
insert into u (id,d,v) values (2,'2024-02-15','up') on conflict (d,id) do nothing;
insert into u (id,d,v) values (2,'2024-04-16','up') on conflict (d,id) do nothing;
insert into u1 (id,d,v) values (2,'2024-02-16','up') on conflict (d,id) do nothing;
insert into u1 (id,d,v) values (1,'2024-01-15','up') on conflict (d,id) do update set d = '2024-02-02';
select tableoid::regclass, * from u order by id;
