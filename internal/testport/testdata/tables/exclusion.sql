-- EXCLUDE constraints: their condition, and every statement that stores rows.
create table a(a int, b int);
insert into a values (1,null),(1,null),(1,5);
alter table a add exclude using btree (a with =) where (b is not null);
insert into a values (1,null);
insert into a values (1,6);
update a set b = 7 where b is null;
update a set b = b + 1;
update a set a = 2, b = 1 where b is null;
select * from a order by 1, 2;
create table c(a int, b int, exclude using btree (a with =) where (b > 3));
insert into c values (1,1),(1,2),(1,4);
insert into c values (1,5);
insert into c values (2,5), (2,1);
update c set a = 1 where b = 5;
update c set b = 9 where a = 2 and b = 1;
copy c from stdin;
3	1
3	9
\.
copy c from stdin;
1	8
\.
merge into c using (values (1,7)) v(x,y) on c.a = v.x and c.b = v.y when not matched then insert values (x,y);
merge into c using (values (1,2)) v(x,y) on c.a = v.x and c.b = v.y when matched then update set b = 11;
insert into c values (1,7) on conflict do nothing;
insert into c values (1,3) on conflict do nothing;
insert into c values (1,7) on conflict (a) do nothing;
select * from c order by 1, 2;
create table d(a int, b int, constraint dx exclude using btree (a with =) deferrable initially deferred);
begin; insert into d values (1,1), (1,2); delete from d where b = 2; commit;
begin; insert into d values (2,1); update d set a = 1; commit;
begin; insert into d values (2,1); update d set a = 1; set constraints dx immediate; rollback;
select * from d;
create table g(b box, k int, exclude using gist (b with &&) where (k > 0));
insert into g values ('(1,1),(0,0)', 0), ('(1,1),(0,0)', 1), ('(1,1),(0,0)', 0);
insert into g values ('(2,2),(1,1)', 2);
insert into g values ('(5,5),(4,4)', 2);
update g set b = '(1,1),(0,0)' where k = 2;
update g set k = 3 where k = 2;
update g set k = 1;
select * from g order by k, b::text;
create table p(a int, b int) partition by list (a);
create table p1 partition of p (constraint px exclude using btree (b with =) where (b > 1)) for values in (1);
create table p2 partition of p for values in (2);
insert into p values (1,1), (1,1), (1,2), (2,2), (2,2);
insert into p values (1,2);
update p set a = 1 where a = 2;
update p set b = 2;
select * from p order by 1, 2;
\set VERBOSITY verbose
create index on a(a) where nope > 1;
create index on a(a) where b;
alter table a add exclude using btree (a with =) where (nope is not null);
create table e(a int, exclude using btree (a with =) where (nope > 1));
create table e(a int, exclude using btree (a with =) where (a));
