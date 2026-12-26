-- views that read themselves
create table lt (a int);
create view v3 as select * from lt;
create view v2 as select * from v3;
create or replace view v3 as select * from v2;
create view v7 as select * from v2;
select * from v2;
select * from v7;
insert into v2 values(1);
\d v2
drop view v7;
create view v8 as select 1 x where exists (select * from v2);
select * from v8;
create view self as select 1 a; create or replace view self as select a from self;
select * from self;
explain select * from self s, v2;
update v2 set a=1;
create view ok1 as select * from lt; create view ok2 as select o1.a from ok1 o1, ok1 o2 where o1.a=o2.a;
select * from ok2, ok2 x, ok1;
create table cta as select * from self;
