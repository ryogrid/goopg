-- Shard :n fails and comes back; :m is the other shard. "$MIXED during N" waits until
-- something sleeps on shard N and then ends the server without a checkpoint.
\set ON_ERROR_STOP off
\pset null NULL
set client_min_messages = warning;
\c :shard1
create function sleeps() returns int language plpgsql as $$ begin perform pg_sleep(60); return 1; end $$; create view slow as select sleeps() as a;
create function nap() returns trigger language plpgsql as $$ begin if new.v = tg_argv[0] then perform pg_sleep(60); end if; return new; end $$;
create trigger t1 before insert on mv_1 for each row execute function nap('slow');
create constraint trigger t2 after insert on mv_1 deferrable initially deferred for each row execute function nap('slow commit');
\c :shard2
create function sleeps() returns int language plpgsql as $$ begin perform pg_sleep(60); return 1; end $$; create view slow as select sleeps() as a;
create function nap() returns trigger language plpgsql as $$ begin if new.v = tg_argv[0] then perform pg_sleep(60); end if; return new; end $$;
create trigger t1 before insert on mv_2 for each row execute function nap('slow');
create constraint trigger t2 after insert on mv_2 deferrable initially deferred for each row execute function nap('slow commit');
\c :self
create foreign table slow (a int) server s:n options (table_name 'slow');
alter server s1 options (add parallel_commit :'parallel', add parallel_abort :'parallel');
alter server s2 options (add parallel_commit :'parallel', add parallel_abort :'parallel');
\c
truncate mv; insert into mv (k, v) values (1, 'one'), (101, 'two');
-- The connections are committed in the order of a hash table by the OID of the user
-- mapping: here shard :n is the first or the second one, as position says. Both
-- mappings are made again: with s1's mapping in bucket 0, no OID of s2's could put s2
-- first (AI-20270102-000001-003).
create procedure in_order(want text) language plpgsql as $$
begin
  for i in 1..6 loop -- with more than 8 entries the table splits its buckets
    perform count(*) from mv;
    exit when (select string_agg(server_name, ',') from postgres_fdw_get_connections()) = want;
    commit;
    drop user mapping for postgres server s1;
    create user mapping for postgres server s1 options (user 'postgres', password_required 'false');
    drop user mapping for postgres server s2;
    create user mapping for postgres server s2 options (user 'postgres', password_required 'false');
    commit;
    perform postgres_fdw_disconnect_all();
    commit;
  end loop;
end $$;
select case when :'position' = 'first' then 's' || :n || ',s' || :m else 's' || :m || ',s' || :n end as wanted \gset
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
call in_order(:'wanted');
\c
set client_min_messages = warning; select count(*) from mv;
select string_agg(server_name, ',') = :'wanted' as in_order from postgres_fdw_get_connections();
\set here '(' :n ' - 1) * 100'
\set there '(' :m ' - 1) * 100'
\echo a query
select count(*) from mv;
\! $MIXED during $N &
select a, (select count(*) from mv) from slow;
\! $MIXED stopped $N
\echo the shard is down
select 1;
select k, v from mv where k = 1 + :there;
select k, v from mv where k = 1 + :here;
select count(*) from mv;
insert into mv (k, v) values (2 + :there, 'while it is down');
insert into mv (k, v) values (2 + :here, 'while it is down');
begin; insert into mv (k, v) values (3 + :there, 'no'); select count(*) from mv; commit;
begin; insert into mv (k, v) values (4 + :there, 'yes'); savepoint s; select count(*) from mv; rollback to s; commit;
\! $MIXED start $N
\echo it is back
select k, v from mv order by k;
\echo a query in a transaction that has written on both shards
begin; insert into mv (k, v) values (5, 'no'), (105, 'no');
\! $MIXED during $N &
select a from slow;
\! $MIXED stopped $N
select 1;
rollback;
\! $MIXED start $N
select k, v from mv order by k;
\echo a write
\! $MIXED during $N &
insert into mv (k, v) values (6 + :there, 'no'), (6 + :here, 'slow');
\! $MIXED start $N
select k, v from mv order by k;
\echo a write in a savepoint
begin; insert into mv (k, v) values (7 + :there, 'no'); savepoint s;
\! $MIXED during $N &
insert into mv (k, v) values (7 + :here, 'slow');
\! $MIXED stopped $N
rollback to s; select count(*) from mv where k > 100 or k < 100; commit;
\! $MIXED start $N
select k, v from mv order by k;
\echo COMMIT
begin; insert into mv (k, v) values (8 + :there, 'other'); insert into mv (k, v) values (8 + :here, 'slow commit');
\! $MIXED during $N &
commit;
\! $MIXED stopped $N
select count(*) from mv where k = 8 + :there;
\! $MIXED start $N
select k, v from mv order by k;
\echo COMMIT without a transaction block
\! $MIXED during $N &
insert into mv (k, v) values (9 + :there, 'other'), (9 + :here, 'slow commit');
\! $MIXED start $N
select k, v from mv order by k;
\echo between two statements of a transaction, and between two transactions
begin; insert into mv (k, v) values (10, 'no'), (110, 'no');
\! $MIXED restart $N
select count(*) from mv; rollback; select count(*) from mv;
\! $MIXED restart $N
select k, v from mv order by k; insert into mv (k, v) values (11, 'last'), (111, 'last'); select k, v from mv order by k;
begin; insert into mv (k, v) values (12, 'no'), (112, 'no');
\! $MIXED restart $N
commit; select k, v from mv order by k;
