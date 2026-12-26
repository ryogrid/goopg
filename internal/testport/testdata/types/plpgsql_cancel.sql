-- OTHERS does not catch the end of a statement by its timeout.
set statement_timeout = 300;
do $$ declare n int; begin select count(*) into n from pg_class a, pg_class b, pg_class c, pg_class d; exception when others then raise notice 'others'; when query_canceled then raise notice 'canceled %', sqlstate; end $$;
do $$ begin perform pg_sleep(10); exception when others then raise notice 'others'; when query_canceled then raise notice 'canceled %', sqlstate; end $$;
do $$ declare i int := 0; begin loop i := i + 1; end loop; exception when others then raise notice 'others'; when query_canceled then raise notice 'canceled %', sqlstate; end $$;
do $$ declare i int := 0; begin begin perform pg_sleep(10); exception when query_canceled then raise notice 'canceled %', sqlstate; end; select count(*) into i from pg_class where relname = 'pg_class'; raise notice '%', i; end $$;
reset statement_timeout;
