create table t(a int primary key, b text); insert into t select i, 'r'||i from generate_series(1,8) i; create index on t using hash (b); vacuum analyze t;
create table e(a int);
\echo == every direction
begin; declare c scroll cursor for select a from t order by a;
fetch absolute 3 from c; fetch relative 2 from c; fetch relative -1 from c; fetch prior from c; fetch next from c; fetch last from c; fetch next from c; fetch prior from c;
fetch absolute -2 from c; fetch first from c; fetch prior from c; fetch next from c; fetch absolute 20 from c; fetch absolute -20 from c; fetch absolute 0 from c; fetch relative 0 from c; fetch relative 1 from c; fetch relative 0 from c;
fetch forward 2 from c; fetch forward -2 from c; fetch backward -2 from c; fetch -1 from c; fetch 0 from c; fetch backward 0 from c; fetch forward 0 from c; fetch absolute 8 from c; fetch 1 from c; fetch 0 from c; fetch relative -1 from c; fetch backward all from c; fetch all from c; fetch absolute 5 from c; fetch backward all in c; fetch forward all in c; fetch backward 3 in c;
rollback;
\set QUIET off
begin; declare c scroll cursor for select a from t order by a;
move absolute 3 from c; move c; move 0 from c; move prior from c; move all from c; move 0 from c; move backward all from c; move 0 from c; move absolute 4 from c; move backward all from c; move last from c; move relative -3 from c; fetch c; move absolute 99 from c; move first from c; move backward 5 from c; move forward 3 in c; move backward 2 in c; fetch c;
commit;
begin; declare c cursor for select * from e; fetch c; fetch prior from c; fetch last from c; fetch absolute 1 from c; fetch backward all from c; move all from c; move backward all from c; fetch 0 from c; rollback;
begin\; declare c cursor for select a from t\; move 3 from c\; fetch c; commit;
begin; select 1\; declare c cursor for select 2\; fetch c; rollback;
begin; declare "C" cursor for select 1; declare c cursor for select 2; fetch c; fetch "C"; close "C"; fetch c; rollback;
\set QUIET on
\echo == no scroll
begin; declare c no scroll cursor for select a from t order by a; fetch 2 from c; savepoint s; fetch prior from c; rollback to s; fetch relative 0 from c; rollback to s; fetch first from c; rollback to s; fetch absolute 4 from c; rollback to s; fetch last from c;
rollback to s; move 0 from c; move absolute 0 from c; rollback to s; move backward all from c; rollback;
begin; declare c no scroll cursor for select a from t order by a; fetch absolute 0 from c; fetch absolute 1 from c; fetch absolute 5 from c; fetch absolute 6 from c; fetch absolute 6 from c;
\echo :LAST_ERROR_SQLSTATE
rollback;
\echo == what is scrollable
create view cs as select name, is_holdable h, is_binary b, is_scrollable s from pg_cursors;
begin;
declare c01 cursor for select * from t; declare c02 cursor for select a+1 from t where b > 'r2'; declare c03 cursor for select * from t order by b; declare c04 cursor for select count(*) from t;
declare c05 cursor for select 1; declare c06 cursor for values (1),(2); declare c07 cursor for select * from generate_series(1,3); declare c08 cursor for select generate_series(1,3);
declare c09 cursor for select * from t join e using (a); declare c10 cursor for select * from t limit 3; declare c11 cursor for select * from t union all select * from t; declare c12 cursor for select * from t union select * from t;
declare c13 cursor for select distinct b from t; declare c14 cursor for select a, row_number() over () from t; declare c15 cursor for with x as materialized (select * from t) select * from x; declare c16 cursor for select * from (select * from t offset 0) x where a > 2;
declare c17 cursor for select * from t for update; declare c18 cursor for select * from t tablesample system (100); declare c19 scroll cursor for select count(*) from t; declare c20 no scroll cursor for select * from t; declare c21 cursor with hold for select * from t; declare c22 insensitive cursor without hold for select * from t; declare c23 asensitive scroll cursor for select * from t;
declare c24 cursor for select * from t where ctid = '(0,1)'; declare c25 cursor for select * from t where false; declare c26 cursor for select * from t where current_user <> 'nobody'; declare c27 cursor for select a from t where a = 3;
select * from cs order by name; select statement from pg_cursors where name = 'c20'; select creation_time <= clock_timestamp(), creation_time > now() - interval '1 minute' from pg_cursors where name = 'c01';
close c05; select count(*) from pg_cursors; commit;
select * from cs order by name; close all; select count(*) from pg_cursors;
set enable_seqscan = off; begin; declare c1 cursor for select * from t where a = 3; declare c2 cursor for select b from t where b = 'r3'; declare c3 cursor for select a from t where a > 2; select * from cs order by name; rollback; reset enable_seqscan;
\echo == options
begin; savepoint s; declare c scroll no scroll cursor for select 1; rollback to s; declare c insensitive asensitive cursor for select 1; 
\echo :LAST_ERROR_SQLSTATE
rollback to s; declare c insensitive cursor for select * from t for update;
\echo :LAST_ERROR_SQLSTATE
rollback to s; declare c scroll cursor for select * from t for share; rollback to s; declare c cursor with hold for select * from t for no key update; rollback to s;
declare c cursor for with d as (delete from t returning *) select * from d; rollback to s; declare c cursor for with d as (delete from t returning *) select * from d for update; rollback;
declare c cursor for select 1; declare c cursor with hold for select 1; declare c cursor with hold for select 2; fetch c; close c; fetch c; move c; close c; declare c cursor sideways for select 1; fetch sideways from c;
begin; declare declare_ cursor for select 1; declare cursor cursor for select 5; fetch from cursor; fetch 1 cursor; move cursor; close cursor; rollback;
\echo == held cursors
begin; declare c cursor with hold for select a from t; fetch 2 from c; commit; fetch c; fetch prior from c; fetch last from c; fetch first from c; fetch absolute -3 from c; close c;
begin; declare c no scroll cursor with hold for select a from t; fetch 2 from c; commit; fetch c; fetch prior from c; fetch c; close c;
\echo == rows changed after DECLARE
begin; declare c cursor for select * from t for update; update t set b = 'x' where a = 1; delete from t where a = 2; fetch 2 from c; update t set b = 'y' where a = 4; fetch 2 from c; rollback;
begin; declare c insensitive cursor for select * from t; insert into t values (9,'n'); delete from t where a = 1; fetch all from c; rollback;
begin isolation level serializable; declare c no scroll cursor for select * from t for update; update t set b = 'q'; fetch all from c; commit;
\echo == CURRENT OF
begin; declare c scroll cursor for select * from t; fetch absolute 3 from c; update t set b = 'c' where current of c returning *; fetch relative 2 from c; delete from t where current of c returning *; fetch prior from c; delete from t where current of c returning *; fetch last from c; delete from t where current of c returning *; move absolute 0 from c; delete from t where current of c returning *; rollback;
\echo == changes of the same transaction are not seen
create table w(a int primary key, b text); insert into w select i, 'r'||i from generate_series(1,3) i;
begin; declare c cursor for select * from w for update; update w set b = 'q'; fetch all from c; rollback;
begin isolation level repeatable read; declare c cursor for select * from w for update; update w set b = 'q' where a = 2; fetch all from c; rollback;
begin; insert into w values (5,'n'); declare c cursor for select ctid,* from w; update w set b = 'q4' where a = 2; insert into w values (6,'k'); delete from w where a = 5; fetch all from c; rollback;
begin; insert into w values (5,'n'); declare c cursor for select ctid,* from w for update; update w set b = 'q4' where a = 2; insert into w values (6,'k'); delete from w where a = 5; fetch all from c; rollback;
begin; declare d cursor for select 1; insert into w values (5,'n'); insert into w values (6,'n'); declare c cursor for select ctid,* from w; insert into w values (7,'n'); fetch all from c; rollback;
begin; declare c cursor for select * from w; insert into w values (9,'m')\; declare d cursor for select a from w\; insert into w values (10,'o'); fetch all from c; fetch all from d; rollback;
