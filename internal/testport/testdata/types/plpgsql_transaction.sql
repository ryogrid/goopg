-- Transactions that a procedure ends, and their characteristics.
create table c5(a int);
create procedure p1() language plpgsql as $$ begin insert into c5 values (1); commit and chain; raise notice '%', current_setting('transaction_isolation'); insert into c5 values (2); rollback and chain; raise notice '%', current_setting('transaction_isolation'); insert into c5 values (3); commit and no chain; raise notice '%', current_setting('transaction_isolation'); set transaction isolation level serializable; raise notice '%', current_setting('transaction_isolation'); commit; raise notice '%', current_setting('transaction_isolation'); set transaction read only; commit and chain; insert into c5 values (4); end $$;
call p1(); select * from c5;
do $$ begin commit and; end $$; do $$ begin commit and no; end $$; do $$ begin commit chain; end $$;
do $$ begin perform 1; raise info '%', current_setting('transaction_isolation'); commit; set transaction isolation level repeatable read; perform 1; raise info '%', current_setting('transaction_isolation'); commit; set transaction isolation level serializable; perform 1; raise info '%', current_setting('transaction_isolation'); commit; end $$;
do $$ begin set transaction isolation level repeatable read; end $$;
create procedure p2() language plpgsql as $$ begin set transaction isolation level repeatable read, read only; insert into c5 values (9); end $$;
do $$ begin commit; call p2(); end $$;
do $$ begin commit; set transaction read only; commit and chain; raise notice '%', current_setting('transaction_read_only'); commit; insert into c5 values (10); raise notice '%', current_setting('transaction_read_only'); end $$;
begin; call p1(); rollback;
table c5; drop table c5; drop procedure p1; drop procedure p2;
