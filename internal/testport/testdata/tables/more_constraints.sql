-- Names, duplicates and errors of constraints.
create table rf(a int primary key); insert into rf values (1),(2),(3);
create table p(a int, b int) partition by list (a);
create table p1 partition of p (b references rf) for values in (1);
create table p2 partition of p (foreign key (b) references rf on delete cascade) for values in (2) partition by list (b);
create table p21 partition of p2 for values in (1,9);
create table p22 partition of p2 (b references rf deferrable initially deferred) for values in (2,8);
create table p3 partition of p for values in (3);
insert into p values (1,9);
insert into p1 values (1,9);
insert into p values (1,1),(3,9);
update p set b=9 where a=1;
update p1 set b=9;
update p set a=1 where a=3;
insert into p values (2,9);
insert into p2 values (2,9);
insert into p values (2,8);
insert into p values (2,1),(2,2);
update p set b = 8 where b = 2;
begin; update p set b=8 where b=2; delete from p where b=8; commit;
select tableoid::regclass,* from p order by 1,2,3;
delete from rf where a=1;
delete from p1; delete from rf where a=1;
select tableoid::regclass,* from p order by 1,2,3;
copy p from stdin;
1	7
\.
merge into p using (values (1,7)) v(x,y) on false when not matched then insert values (x,y);
\set VERBOSITY verbose
create table m(a int, b int, constraint x check (a>0) no inherit, constraint y foreign key(b) references rf, unique(a,b), unique(b,a), unique(a,b) , primary key(b));
select conname, contype from pg_constraint where conrelid='m'::regclass and contype<>'n' order by 1;
create table m2(a int, foreign key (nope) references rf);
create table m3(a int, primary key(a,a));
create table m4(a int, unique(a) include (zz));
create table m5(a int check (m5 is not null and tableoid > 0 and m5.a > 0));
alter table m add check (zz > 1);
alter table m add constraint x check (a > 5);
alter table m add constraint x unique (a);
alter table m add constraint y foreign key (a) references rf;
alter table m add foreign key (b) references rf;
alter table m add unique(a), add unique(a);
alter table m add column c int check (c > 0) check (c > 1) unique references rf references rf(a) constraint u2 unique;
alter table m add column d int null not null;
alter table m add column e int default 1 default 2;
alter table m add column f int primary key;
select conname, contype, pg_get_constraintdef(oid) from pg_constraint where conrelid='m'::regclass and contype<>'n' order by 1;
\set VERBOSITY default
insert into m values (1,1,0);
\set VERBOSITY verbose
create table ip(a int default 3, b int, constraint k check (a > 0), constraint n check (b > 0) not enforced);
create table i1(a int default 5) inherits (ip);
insert into i1(b) values (1); select * from i1;
create table i2(constraint k check (a > 1)) inherits (ip);
create table i3(constraint k check (a>0), constraint n check (b > 0)) inherits (ip);
create table i4(constraint k check (a>0) no inherit) inherits (ip);
create table ip2(a int, constraint k check (a > 1));
create table i5() inherits (ip, ip2);
create table ip3(a int, constraint k check (a > 0), constraint n check (b2 > 0), b2 int);
create table i6() inherits (ip, ip3);
create table i7(like ip including constraints) inherits (ip);
create table i8(like ip including constraints, constraint k check (a > 3));
select conrelid::regclass::text r, conname, conislocal, coninhcount, conenforced, convalidated, connoinherit, pg_get_constraintdef(oid) from pg_constraint where conrelid::regclass::text ~ '^i' and contype='c' order by 1,2;
create table "Q x"("A b" int not null check ("A b" > 0) unique, primary key("A b"));
select conname from pg_constraint where conrelid='"Q x"'::regclass order by 1;
prepare s as select 1;
create function mk() returns void language plpgsql as $$ begin create table lk(like rf including all); drop table lk; end $$;
select mk(); select mk();
create table e1(a int primary key, b int references e1, c int, foreign key (c) references e1);
\set VERBOSITY default
insert into e1 values (1,1,1),(2,1,3);
\set VERBOSITY verbose
create table if not exists e1(a int null not null);
create table e2(a int null not null);
create table t9(a serial default 4);
create table t10(a int, constraint t10_a_check check (a>1), check (a>0));
select conname, pg_get_constraintdef(oid) from pg_constraint where conrelid='t10'::regclass order by 1;
create table t11 (a int primary key deferrable initially deferred, b int unique not deferrable, c int references rf not deferrable initially immediate);
create table t12 (a int check (a>0) deferrable);
create table t12 (a int unique deferrable not deferrable);
create table t12 (a int unique not deferrable initially deferred);
create table t12 (a int unique initially deferred initially immediate);
create table t12 (a int initially deferred);
create table t12 (a int not enforced);
create table t12 (a int check (a>0) not enforced enforced);
