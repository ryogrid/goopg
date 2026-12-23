-- A row that goes through a partitioned table is checked against the foreign
-- keys of the partition too.
create table rf(a int primary key); insert into rf values (1),(2),(3);
create table inhp(a int, b int); create table inhc(foreign key (b) references rf) inherits (inhp);
insert into inhc values (1,1); update inhp set b = 9; update inhp set b = 2; select * from inhp;
create table p(x int, a int, b int) partition by list (a);
alter table p drop column x;
create table p1 partition of p (b references rf) for values in (1);
create table p2 partition of p (constraint second foreign key (b) references rf deferrable initially deferred) for values in (2) partition by list (b);
create table p21 partition of p2 (b references rf) for values in (1,9);
create table p22 partition of p2 for values in (2,8);
create table p3 partition of p for values in (3) partition by list (b);
create table p31 partition of p3 for values in (1,9,2);
insert into p values (3,1),(3,9),(1,1),(2,2);
begin; insert into p values (2,8); insert into p values (3,2); commit;
begin; insert into p values (2,8); delete from p where b = 8; commit;
begin; update p set b = 8 where a = 2; commit;
begin; set constraints all immediate; insert into p values (2,8); rollback;
begin; insert into p values (2,8); set constraints second immediate; rollback;
update p set a = 1 where a = 3;
update p set a = 1, b = 1 where a = 3;
select tableoid::regclass, * from p order by 1,2,3;
insert into p values (1,9) on conflict do nothing;
copy p from stdin;
1	2
1	9
\.
with x as (insert into p values (1,9) returning *) select * from x;
merge into p using (values (1,9)) v(x,y) on p.a = v.x when matched then update set b = y;
alter table p add foreign key (b) references rf;
delete from p where b not in (select a from rf);
alter table p add foreign key (b) references rf;
insert into p values (3,9);
alter table p detach partition p1;
insert into p1 values (1,9);
truncate rf;
delete from rf where a = 2;
