-- Transactions over both shards; 0 to 99 of mv is on shard 1, 100 and more on shard 2.
\set ON_ERROR_STOP off
truncate mv;
\set left 'select k, v from mv order by k'
begin; insert into mv (k, v) values (1, 'c'), (101, 'c'); select count(*) from mv; commit; :left;
begin; insert into mv (k, v) values (2, 'r'), (102, 'r'); update mv set v = 'r' where k = 1; :left; rollback; :left;
\echo savepoints
begin; insert into mv (k, v) values (3, 'a'); savepoint s1; insert into mv (k, v) values (4, 'b'), (104, 'b'); savepoint s2; delete from mv where k < 3; :left; rollback to s2; :left; rollback to s1; :left; insert into mv (k, v) values (105, 'd'); release s1; commit; :left;
begin; savepoint a; insert into mv (k, v) values (6, 'x'); savepoint b; insert into mv (k, v) values (106, 'x'); release b; rollback to a; insert into mv (k, v) values (7, 'y'); commit; :left;
\echo an error on one shard
begin; insert into mv (k, v) values (8, 'e'); insert into mv (k, v) values (101, 'dup'); select 1; commit; begin; insert into mv (k, v) values (108, 'e'); insert into mv (k, v) values (1, 'dup'); commit; :left;
insert into mv (k, v) values (8, 'e'), (109, 'e'), (101, 'dup'); insert into mv (k, v) values (108, 'e'), (9, 'e'), (1, 'dup'); :left;
begin; insert into mv (k, v) values (10, 's'); savepoint s; insert into mv (k, v) values (110, 's'), (101, 'dup'); rollback to s; insert into mv (k, v) values (111, 's'); savepoint s; insert into mv (k, v) values (1, 'dup'); rollback to s; commit; :left;
\echo PL/pgSQL
do $$ begin insert into mv (k, v) values (20, 'p'), (120, 'p'); begin insert into mv (k, v) values (21, 'q'), (121, 'q'); insert into mv (k, v) values (101, 'dup'); exception when unique_violation then raise notice 'caught % %', sqlstate, sqlerrm; end; insert into mv (k, v) values (22, 'p'), (122, 'p'); end $$; :left;
do $$ declare n int; begin for i in 1..6 loop begin insert into mv (k, v) values (30 + i, 'l'); insert into mv (k, v) values (130 + i, 'l'); if i % 2 = 0 then raise exception 'no %', i; end if; if i = 5 then insert into mv (k, v) values (1, 'dup'); end if; exception when others then raise notice '% %', i, sqlstate; end; end loop; select count(*) into n from mv; raise notice 'n = %', n; end $$; :left;
do $$ begin begin insert into mv (k, v) values (40, 'z'); perform 1 / (k - 40) from mv where k = 40; exception when division_by_zero then raise notice 'div'; end; update mv set v = v || '+' where k in (1, 101); end $$; :left;
create procedure pr() language plpgsql as $$ begin for i in 50..53 loop insert into mv (k, v) values (i, 'pr'), (i + 100, 'pr'); if i % 2 = 0 then commit; else rollback; end if; end loop; end $$; call pr(); :left;
\echo isolation levels
begin isolation level repeatable read; select count(*) from mv; insert into mv (k, v) values (60, 'rr'), (160, 'rr'); select count(*) from mv; commit; begin isolation level serializable; update mv set v = 'ser' where k in (60, 160); commit; :left; begin read only; insert into mv (k, v) values (61, 'ro'); rollback; begin read only; select count(*) from mv; commit;
begin; set transaction read only; select k from mv where k = 1 for update; rollback; begin; select k from mv where k in (1, 101) order by k for update; update mv set v = 'locked' where k in (1, 101); commit; :left;
\echo cursors
begin; declare c cursor for select k from mv order by k; fetch 2 from c; insert into mv (k, v) values (0, 'late'); fetch 2 from c; savepoint s; fetch 1 from c; rollback to s; fetch 1 from c; commit; begin; declare c cursor for select k, v from mv where k in (1, 101) for update; fetch 1 from c; update mv set v = 'cur' where current of c; rollback;
begin; declare h cursor with hold for select k from mv order by k; fetch 1 from h; commit; fetch 2 from h; close h; prepare transaction 'x'; begin; insert into mv (k) values (62); prepare transaction 'x'; rollback prepared 'x'; :left;
