-- Checks and actions of foreign keys.
create schema fk1; set search_path=fk1;
create table pa(a int primary key, b int unique, c int);
create table ch(id int primary key, a bigint references pa on update cascade on delete cascade, b int references pa(b) on update set null);
create table cd(id int, a int default 9 references pa on update set default);
create table cn(id int, a int references pa);
create table cr(id int, a int references pa on update restrict);
insert into pa select i,i,i from generate_series(1,9) i;
insert into ch values(1,1,1),(2,2,2); insert into cd values(1,3); insert into cn values(1,4); insert into cr values(1,5);
update pa set a=11,b=11 where a=1; select * from ch order by 1;
update pa set a=12 where a=2; select * from ch order by 1;
update pa set c=0; update pa set b=20 where a=12; select * from ch order by 1;
update pa set a=13 where a=3; select * from cd;
update pa set a=14 where a=4;
update pa set a=15 where a=5;
update pa set a=a where a=4;
delete from pa where a=9; delete from pa where a=11; select * from ch order by 1;
insert into pa values(4,99,1) on conflict(a) do update set a=44;
merge into pa using (values(4)) v(x) on pa.a=v.x when matched then update set a=45;
merge into pa using (values(12)) v(x) on pa.a=v.x when matched then update set a=46; select * from ch order by 1;
update pa set a=47 from (values(4)) v(x) where pa.a=v.x;
create function chg() returns trigger language plpgsql as $$ begin new.a=new.a+100; return new; end $$;
create trigger t before update on pa for each row execute function chg();
update pa set c=7 where a=46; select * from ch order by 1; update pa set c=7 where a=4;
drop trigger t on pa;
\echo == self
create table s(a int primary key, p int references s on update cascade on delete set null);
insert into s values(1,null),(2,1),(3,2); update s set a=a*10; select * from s order by 1; update s set a=5 where a=10; select * from s order by 1;
delete from s where a=5; select * from s order by 1;
\echo == deferred
create table d(a int references pa deferrable initially deferred);
insert into d values(7);
begin; update pa set a=70 where a=7; select 1; update pa set a=7 where a=70; commit;
select a from pa where a in (7,70); drop table d;
\echo == partitions
create table p(a int primary key, x int) partition by list(a); create table p1 partition of p for values in(1,11); create table p2 partition of p for values in(2,22);
create table rp(a int references p on update cascade); create table rn(a int references p); 
insert into p values(1),(2); insert into rp values(1); insert into rn values(2);
update p set a=22 where a=1; select * from rp; select tableoid::regclass,* from p;
update p set a=11 where a=2; update p set a=11 where a=22; select * from rp;
delete from p where a=2; delete from p where a=11;
create table rl(a int references p1); insert into rl values(11); 
update p set a=22 where a=11; update p1 set a=1 where a=11;
\echo == middle
create table m(a int, b int, primary key(a,b)) partition by list(a); create table m1 partition of m for values in(1,2) partition by list(b); create table m11 partition of m1 for values in(1); create table m12 partition of m1 for values in(2);
create table rm(a int,b int, constraint rm_fkey foreign key(a,b) references m1); insert into m values(1,1); update m set b=2; insert into rm values(1,1); update m set a=2; update m1 set b=2;
\echo == names in two schemas
create schema fk2; create table fk2.pa(a int primary key); create table fk2.x(a int references fk2.pa); create table y(a int references fk2.pa);
insert into fk2.pa values(100); insert into fk2.x values(100); insert into y values(100); insert into y values(4); insert into fk2.x values(4);
delete from fk2.pa; select conname, confrelid::regclass, pg_get_constraintdef(oid) from pg_constraint where conname in('x_a_fkey','y_a_fkey') order by 1;
alter table fk2.pa rename to pb; insert into y values(5); select pg_get_constraintdef(oid) from pg_constraint where conname='y_a_fkey';
truncate fk2.pb; truncate pa;
\echo == cascades run triggers and keep indexes
create table t1(a int primary key); create table t2(id int primary key, a int references t1 on delete cascade); create table t3(a int references t2 on delete set null);
create index on t3(a); insert into t1 values(1),(2); insert into t2 values(1,1),(2,2); insert into t3 values(1),(2);
create function say() returns trigger language plpgsql as $$ begin raise notice '% % % % %', tg_when, tg_op, tg_table_name, old, new; return coalesce(new,old); end $$;
create trigger b before delete on t2 for each row execute function say(); create trigger a after delete on t2 for each row execute function say();
create trigger b before update on t3 for each row execute function say();
delete from t1 where a=1; select * from t2; select * from t3; insert into t2 values(1,2); insert into t3 values(1);
\echo == copy
copy t2 from stdin;
7	2
8	77
\.
copy t2 from stdin;
7	2
\.
select * from t2 order by 1;
