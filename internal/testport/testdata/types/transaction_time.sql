-- now() is the start of the transaction, statement_timestamp() that of the message
begin; create temp table x as select now() a; select pg_sleep(0.01); select now() = a, current_timestamp = a, localtimestamp = a::timestamp, statement_timestamp() > a from x; select pg_sleep(0.01)\; select now() = a from x; prepare p as select now() = a from x; execute p; commit;
select now() > a from x; insert into x select now()\; select pg_sleep(0.01)\; select count(distinct a), bool_or(a=now()) from x; 
begin; select pg_sleep(0.01); select statement_timestamp() > now(), transaction_timestamp() = now(); commit;
select statement_timestamp() = now()\; select pg_sleep(0.01)\; select statement_timestamp() > now(), clock_timestamp() > statement_timestamp();
do $$ begin perform pg_sleep(0.01); raise notice '%', statement_timestamp() = now(); commit; raise notice '% %', statement_timestamp() < now(), now() < clock_timestamp(); end $$;
create procedure sd() language plpgsql security definer as $$ begin commit; end $$; call sd(); 
create procedure cf() language plpgsql set work_mem = '1MB' as $$ begin commit; end $$; call cf(); 
create function st() returns bool language sql stable as $$ select statement_timestamp() > now() $$;
begin; select pg_sleep(0.01); select st(); prepare x as select statement_timestamp() > now(); execute x; create view v as select statement_timestamp() > now() as b; select * from v; rollback;
drop function st; drop procedure sd, cf;
drop table x;
begin; create temp table y as select now() a; select pg_sleep(0.01); commit and chain; select now() > a, now() = statement_timestamp() from y; select pg_sleep(0.01); select now() < statement_timestamp(), now() < timeofday()::timestamptz; commit\; select now() = statement_timestamp();
begin; declare c cursor for select statement_timestamp() > now(); select pg_sleep(0.01); fetch c; commit;
drop table y;
set timezone = 'America/New_York';
select right(timeofday(), 3) in ('EST', 'EDT'), timeofday()::timestamptz between now() and now() + '10 s';
