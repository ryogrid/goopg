create table la(id int primary key, x int);
insert into la select i, i%7 from generate_series(1,500) i;
vacuum analyze la;
create or replace function fs() returns setof text language plpgsql as $$
declare r text; begin
 for r in explain (costs off) select * from la where id=5 loop return next r; end loop;
 set local enable_indexscan=off; set local enable_bitmapscan=off;set local enable_indexonlyscan=off;
 for r in explain (costs off) select * from la where id=5 loop return next r; end loop;
 perform set_config('enable_seqscan','off',true), set_config('enable_indexscan','on',true);
 for r in execute 'explain (costs off) select * from la where id=5' loop return next r; end loop;
 perform set_config('enable_seqscan','on',true), set_config('enable_indexscan','off',true);
 return query explain (costs off) select * from la where id=5;
 return query execute 'show enable_indexscan';
end $$;
begin; select * from fs(); explain (costs off) select * from la where id=5; commit; explain (costs off) select * from la where id=5;
create or replace function fs2() returns setof text language plpgsql set enable_indexscan=off set enable_bitmapscan=off as $$
begin return query explain (costs off) select * from la where id=5; end $$;
select * from fs2();explain (costs off) select * from la where id=5;
create or replace function fs3() returns setof text language sql set enable_indexscan=off set enable_bitmapscan=off as $$ select * from fs2() $$; select * from fs3();
do $$ declare r record; begin set enable_indexscan=off; set enable_bitmapscan=off; for r in explain (costs off) select * from la where id=5 loop raise notice '%', r; end loop; reset all; for r in explain (costs off) select * from la where id=5 loop raise notice '%', r; end loop; end $$;
create or replace function fs4() returns text language plpgsql as $$ declare a text; b text; begin set local enable_seqscan=off; select count(*) into a from la; begin set local enable_seqscan=on; raise exception 'x'; exception when others then null; end; return current_setting('enable_seqscan')||a; end $$; begin; select fs4(); commit;
drop function fs,fs2,fs3,fs4;
-- A FOR loop without .. is over a query.
do $$ declare r record; n int := 0; begin for r in values (1), (2) loop n := n + r.column1; end loop; for r in table la loop n := n + 1; end loop; for i in 1..2 loop n := n + 1000; end loop; raise exception '%', n; exception when raise_exception then create temp table t as select sqlerrm e; end $$;
select e from t;
