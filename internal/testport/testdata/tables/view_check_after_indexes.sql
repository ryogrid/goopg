-- INSERT with ON CONFLICT into a view WITH CHECK OPTION, and the order of the checks
create schema oc; set search_path=oc; create table p (a int, b int default 1, c text) partition by list (b); create table p1 partition of p for values in (0,1); create table p2 partition of p default; create view v as select a, b, c from p where b<>1 with check option; create table q (a int primary key, b int default 1); create view w as select * from q where b<>1 with check option;
insert into v(a) values (7) on conflict do nothing returning *;
insert into v(a) values (7) returning *;
insert into w(a) values (7) on conflict do nothing returning *;
insert into w(a) values (7) on conflict (a) do update set b=2 returning *;
insert into w values (7,2); insert into w values (7,1) on conflict do nothing; insert into w values (7,1) on conflict (a) do update set b=3 returning *; insert into w values (7,3) on conflict (a) do update set b=1 returning *;
alter table p add unique (a,b); insert into v(a) values (8) on conflict do nothing returning *; insert into v(a) values (8) on conflict (a,b) do update set c='x' returning *;
select * from p; select * from q;
drop schema oc cascade;
create schema oc; set search_path=oc; create table q (a int primary key, b int default 1); create view w as select * from q where b<>1 with check option; insert into q values (7,2);
insert into w values (7,1); insert into w values (8,1); with m as (insert into w values (7,1) returning *) select * from m; update w set a=9, b=1; merge into w using (values (7)) s(x) on false when not matched then insert values (x,1); merge into w using (values (9)) s(x) on false when not matched then insert values (x,1);
create table pp (a int primary key, b int) partition by list (a); create table pp1 partition of pp default; create view wp as select * from pp where b<>1 with check option; insert into pp values (7,2); insert into wp values (7,1); insert into wp values (8,1); insert into wp values (8,3) returning *; select * from q; select * from pp;
