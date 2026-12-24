create table pt(k int, v int) partition by list(k);
create table pt1 partition of pt for values in (1);
create table pt2 partition of pt for values in (2);
create table pt3(v int, k int); alter table pt attach partition pt3 for values in (3);
insert into pt values (1,10),(2,20),(3,30),(1,11),(2,21),(3,31);
create table par(a int, b text); create table kid(c int) inherits (par);
insert into par values (1,'p1'),(2,'p2'); insert into kid values (1,'k1',1),(2,'k2',2);
create table o(id int primary key, x int); insert into o select i, i*10 from generate_series(1,5) i;
create table big(id int primary key, x int); insert into big select i, i from generate_series(1,3000) i;
create view ov as select * from o; create view ou as select id, x from o where id < 4;
vacuum analyze big;
\set st 'select tableoid::regclass, k, v from pt order by k, v'
\echo == a partitioned table, FOR UPDATE
begin; declare c cursor for select * from pt where k=2 for update; fetch c; update pt set v=v+1 where current of c returning tableoid::regclass, *; :st; delete from pt where current of c returning *; :st; rollback;
\echo == a partitioned table, no lock
begin; declare c cursor for select * from pt order by k; fetch 3 from c; savepoint a; update pt set v=v+1 where current of c; rollback to a; close c;
declare c cursor for select * from pt; fetch 3 from c; update pt set v=v+100 where current of c returning *; update pt set v=v+100 where current of c returning *; :st; delete from pt where current of c returning *; :st; rollback;
\echo == the partition itself, or another one
begin; declare c cursor for select * from pt where k=2; fetch c; update pt2 set v=0 where current of c returning *; savepoint a; update pt1 set v=0 where current of c; rollback to a; declare d cursor for select * from pt where k=2 for update; fetch d; update pt1 set v=0 where current of d; rollback;
begin; declare c cursor for select * from pt2; fetch c; savepoint a; update pt set v=0 where current of c; rollback to a; update only pt set v=0 where current of c; rollback;
\echo == a row that moves to another partition
begin; declare c cursor for select * from pt where k=1 for update; fetch c; update pt set k=3 where current of c returning *; update pt set v=99 where current of c returning *; :st; rollback;
\echo == inheritance
begin; declare c cursor for select * from par for update; fetch 3 from c; update par set b=b||'x' where current of c returning tableoid::regclass, *; select tableoid::regclass, * from par order by 1,2; delete from par where current of c; select tableoid::regclass, * from par order by 1,2; rollback;
begin; declare c cursor for select * from only par; fetch c; savepoint a; update par set b='z' where current of c; rollback to a; update only par set b='z' where current of c returning *; rollback;
\echo == joins
begin; declare c cursor for select * from pt join o on o.id = pt.k where k=2; fetch c; update o set x=0 where current of c; rollback;
begin; declare c cursor for select * from pt join o on o.id = pt.k where k=2 for update of o; fetch c; update o set x=0 where current of c returning *; savepoint a; update pt set v=0 where current of c; rollback;
begin; declare c cursor for select * from pt join o on o.id = pt.k where k=2 for update; fetch c; update o set x=0 where current of c returning *; update pt2 set v=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o a join o b on a.id = b.x/10 where a.id=2 for update; fetch c; update o set x=0 where current of c; rollback;
begin; declare c cursor for select * from o a join o b on a.id = b.x/10 where a.id=2 for update of b; fetch c; update o set x=0 where current of c returning *; rollback;
\echo == other plans
begin; declare c cursor for select * from o union all select * from big; fetch 6 from c; update big set x=0 where current of c returning *; delete from o where current of c; rollback;
begin; declare c cursor for select * from o union all select * from o; fetch 6 from c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select count(*) from o; fetch c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o order by x desc; fetch c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o order by x desc for update; fetch c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select x+1 from o where x > 20 limit 2; fetch 2 from c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select id from big where id between 2000 and 2002; fetch 2 from c; update big set x=0 where current of c returning *; delete from big where current of c returning *; rollback;
begin; declare c cursor for select id from big order by id desc; fetch 2 from c; update big set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from (select * from o offset 0) s where x > 10; fetch c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select *, (select max(id) from big) from ov; fetch 2 from c; update o set x=0 where current of c returning *; update ov set x=0 where current of c returning *; rollback;
begin; declare c cursor for select 1; fetch c; update o set x=0 where current of c; rollback;
begin; declare c cursor for select * from generate_series(1,3); fetch c; update o set x=0 where current of c; rollback;
\echo == positions
begin; declare c cursor for select * from o; update o set x=0 where current of c; rollback;
\echo :LAST_ERROR_SQLSTATE
begin; declare c cursor for select * from o; fetch 9 from c; update o set x=0 where current of c; rollback;
begin; declare c cursor for select * from o; fetch all from c; update o set x=0 where current of c; rollback;
begin; declare c cursor for select * from o; fetch 5 from c; update o set x=0 where current of c returning *; rollback;
begin; declare c scroll cursor for select * from o; fetch 9 from c; fetch backward c; fetch backward c; update o set x=0 where current of c returning *; fetch backward all from c; update o set x=0 where current of c; rollback;
begin; declare c scroll cursor for select * from o; move 3 from c; fetch 0 from c; update o set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o; fetch all from c; update pt set v=0 where current of c; rollback;
begin; declare c cursor with hold for select * from o; fetch c; update o set x=0 where current of c returning *; commit; update o set x=1 where current of c; close c;
update o set x=0 where current of nope;
\echo :LAST_ERROR_SQLSTATE
delete from pt where current of nope;
select * from o order by id;
\echo == a row that is gone, or no longer in the result
begin; declare c cursor for select * from o where x=20; fetch c; delete from o where current of c returning *; delete from o where current of c returning *; update o set x=1 where current of c returning *; rollback;
begin; declare c cursor for select * from o where x=20 for update; fetch c; update o set x=1 where current of c returning *; update o set x=x+1 where current of c returning *; update o set x=x+1 where id=2; update o set x=x+1 where current of c returning *; rollback;
\echo == FROM, USING, CTE, PREPARE, a view
begin; declare c cursor for select * from o; fetch 2 from c; update o set x=pt.v from pt where current of c returning *; rollback;
begin; declare c cursor for select * from o; fetch 2 from c; delete from o using pt where current of c returning o.*; select * from o order by 1; rollback;
begin; declare c cursor for select * from pt; fetch 2 from c; with u as (update pt set v=0 where current of c returning *) select * from u; :st; rollback;
begin; declare c cursor for select * from pt; fetch 2 from c; prepare p as update pt set v=v+1 where current of c returning *; execute p; fetch c; execute p; fetch 5 from c; execute p; rollback; deallocate p;
begin; declare c cursor for select * from ou; move c; update ou set x=0 where current of c; rollback;
create function f() returns void language sql as $$ update pt set v = v + 1000 where current of c $$;
begin; declare c cursor for select * from pt; fetch 2 from c; select f(); :st; rollback;
\echo == EXPLAIN
begin; declare c cursor for select * from o; fetch 2 from c;
explain (costs off) update o set x=0 where current of c;
explain (costs off) delete from o where current of c returning *;
rollback;
\echo == triggers
create function tr() returns trigger language plpgsql as $$ begin raise notice '% % %', tg_table_name, tg_op, old; if tg_op='DELETE' then return old; end if; return new; end $$;
create trigger t1 before update or delete on pt for each row execute function tr();
begin; declare c cursor for select * from pt where k=2 for update; fetch c; update pt set v=v+1 where current of c; delete from pt where current of c; :st; rollback;
drop trigger t1 on pt;
\echo == more plans
begin; declare c cursor for select * from big; fetch 700 from c \g /dev/null
update big set x=-1 where current of c returning *; delete from big where current of c returning *; select count(*) from big; rollback;
set enable_seqscan=off; set enable_indexscan=off; set enable_indexonlyscan=off;
begin; declare c cursor for select * from big where id between 10 and 12; fetch 2 from c; update big set x=-1 where current of c returning *; rollback;
reset all;
begin; declare c cursor for select ctid from pt; fetch 3 from c; update pt set v=-1 where current of c returning *; rollback;
begin; declare c cursor for select * from pt where k = 2 or k = 3; fetch 3 from c; delete from pt where current of c returning *; rollback;
begin; declare c cursor for select * from pt where v > 20 for no key update; fetch 2 from c; update pt set v=-1 where current of c returning *; rollback;
begin; declare c cursor for select * from par p where exists (select from o where o.id = p.a) for update of p; fetch 2 from c; update par set b='q' where current of c returning *; rollback;
begin; declare c cursor for select * from pt left join o on o.id=pt.k+4 order by v for update of pt; fetch 4 from c; update pt set v=-1 where current of c returning *; rollback;
\echo == a transaction that is rolled back in part
begin; declare c cursor for select * from o where id=3 for update; fetch c; savepoint a; update o set x=1 where current of c returning *; rollback to a; update o set x=x+1 where current of c returning *; rollback;
create table tt(k int, v int) partition by list(k); create table tt1 partition of tt for values in (1); create table tt2 partition of tt for values in (2); insert into tt values (1,10),(2,20),(1,11),(2,21);
create table o2(id int primary key, x int); insert into o2 select i, i*10 from generate_series(1,5) i;
\echo == a tid scan
begin; declare c cursor for select * from o2 where ctid = any('{"(0,2)","(0,4)"}'); fetch 2 from c; update o2 set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o2 where ctid = '(0,2)' for update; fetch 1 from c; update o2 set x=0 where current of c returning *; update o2 set x=x+1 where current of c returning *; rollback;
begin; declare c cursor for select * from tt where ctid = '(0,2)'; fetch 2 from c; update tt set v=0 where current of c returning *; rollback;
begin; declare c cursor for select * from tt where ctid = '(0,2)' for update; fetch 1 from c; delete from tt1 where current of c returning *; rollback;
begin; select * from tt where ctid = '(0,2)' for update; rollback;
begin; declare c cursor for select o2.* from o2 join tt on tt.v = o2.x+1 where o2.ctid = '(0,2)' for update of o2; fetch 1 from c; update o2 set x=0 where current of c returning *; rollback;
begin; declare c cursor for select * from o2 where ctid = '(0,2)'; fetch 2 from c; update o2 set x=0 where current of c returning *; rollback;
