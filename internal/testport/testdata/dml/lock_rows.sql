-- SELECT ... FOR UPDATE locks a row when it returns it
create table lr (a int, k int);
insert into lr select i, i % 2 from generate_series(1, 6) i;
create table lrk (k int primary key, n text);
insert into lrk values (0, 'even'), (1, 'odd');
create view lr_mine as select a from lr where xmax::text = txid_current()::text;

begin;
declare c cursor for select a from lr order by a for update;
fetch 2 from c;
select * from lr_mine order by a;
update lr set a = 50 where current of c;
delete from lr where a = 3;
update lr set a = 40 where a = 4;
-- not the rows that this transaction has changed since
fetch all from c;
fetch 1 from c;
rollback;

begin;
declare c cursor for select a from lr for share;
fetch 1 from c;
delete from lr where a in (2, 3);
fetch 1 from c;
select * from lr_mine order by a;
rollback;

-- a join, of which one side is locked
begin;
declare c cursor for select a, n from lr join lrk using (k) order by a for update of lr;
fetch 1 from c;
delete from lr where a = 2;
fetch 2 from c;
select * from lr_mine order by a;
rollback;

-- the rows that OFFSET skips are locked, those behind LIMIT are not
begin;
select a from lr order by a offset 1 limit 2 for update;
select * from lr_mine order by a;
rollback;
begin;
select a from lr order by a limit 0 for update;
select * from lr_mine order by a;
rollback;

-- EXISTS takes the first row
begin;
select exists (select from lr where a > 2 for update);
select * from lr_mine order by a;
rollback;
begin;
select k, exists (select from lr where lr.k = lrk.k and a > 1 for update) from lrk order by k;
select * from lr_mine order by a;
rollback;

drop view lr_mine;
drop table lr, lrk;
