-- Cursors whose rows do not fit into work_mem.
set work_mem = '64kB';
create table cw (a int primary key, b text);
insert into cw select i, 'row ' || i || repeat('x', 50) from generate_series(1, 20000) i;
analyze cw;
begin;
declare c scroll cursor for select a, left(b, 9) from cw order by b desc;
fetch 2 from c;
move all in c;
fetch backward 3 from c;
fetch absolute 11000 from c;
fetch backward 2 from c;
fetch relative -5000 from c;
fetch first from c;
fetch last from c;
fetch next from c;
fetch prior from c;
move backward all in c;
fetch next from c;
commit;
-- the current row, after steps back
begin;
declare c scroll cursor for select a from cw where a > 0;
move 15000 in c;
move backward 3000 in c;
fetch relative 0 from c;
delete from cw where current of c;
fetch backward 1 from c;
delete from cw where current of c;
select a from generate_series(1, 20000) a except select a from cw order by a;
rollback;
-- holdable cursors keep their rows after the transaction
begin;
declare h cursor with hold for select a, left(b, 9) from cw order by a;
declare hn no scroll cursor with hold for select a from cw order by a desc;
declare hs scroll cursor with hold for select a + 1 as a1 from cw order by b;
fetch 3 from h;
move 100 in hn;
commit;
insert into cw values (0, 'later');
select count(*) > 0 as files from pg_ls_dir('base/pgsql_tmp');
fetch 2 from h;
move 19990 in h;
fetch all from h;
fetch 2 from hn;
fetch backward 1 from hn;
fetch last from hs;
fetch backward 2 from hs;
fetch absolute 7 from hs;
close h; close hn; close hs;
select count(*) > 0 as files from pg_ls_dir('base/pgsql_tmp');
-- a cursor of a subtransaction goes with it, also after it has gone back
begin;
savepoint s;
declare c cursor for select a from cw;
move 12000 in c;
move 1 in c;
move backward 11990 in c;
fetch 1 from c;
rollback to s;
select name from pg_cursors;
rollback;
-- an error in the middle of a FETCH ALL comes before any row
begin;
declare c cursor for select 10 / (a - 9000) from cw where a > 8995;
fetch all from c;
rollback;
-- all rows at once, counted by psql
begin;
declare c cursor for select a, b from cw;
\o /dev/null
fetch all from c;
\o
fetch all from c;
fetch backward 1 from c;
commit;
-- loops of PL/pgSQL
do $$
declare r record; n bigint := 0; c scroll cursor for select a from cw order by a;
begin
  for r in select a, b from cw loop n := n + r.a; end loop;
  raise notice '%', n;
  open c; move all in c; fetch prior from c into r; raise notice '%', r;
  move backward 15000 in c; fetch prior from c into r; raise notice '%', r;
end $$;
drop table cw;
