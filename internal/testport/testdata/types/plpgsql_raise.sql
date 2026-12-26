\set VERBOSITY terse
create table kw(key int, "table" int, value text);
create function kwf() returns trigger language plpgsql as $$ begin new.key := new.key + 1; new.table := 7; select 'v' into new.value; return new; end $$;
create trigger kwt before insert on kw for each row execute function kwf();
insert into kw values (1, 2, 'a') returning *;
do $$ declare r record; begin select 1 as key, 2 as "select" into r; r.key := 5; r.select := 6; raise notice '% % %', r, r.key, r.select; end $$;
select x.select, x.key from (select 1 as "select", 2 as key) x;
select (x).select from (select 1 as "select", 2 as key) x;
select x.from, x.select as a from (select 1 as "select", 2 as "from") x where x.select = 1;
do $$ declare r record; x int; begin select 1 as key, 2 as "select" into r; raise notice '%', r.select; x := r.select; raise notice '%', x; x := r."select" + 1; raise notice '%', x; raise notice '%', r.nosuch; end $$;
do $$ declare x int; begin raise notice '%', 1/0; end $$;
do $$ declare x int; begin raise notice '%', (select 1 limit 1), 2; end $$;
do $$ begin raise nosuch; end $$;
do $$ begin raise notice '% %', 1; end $$;
do $$ begin raise notice '% %% %', 1, null; end $$;
do $$ begin raise notice E'a\tb %', 'x, y' using detail = 'd', hint := 'h' || 'i'; end $$;
create function f() returns void language plpgsql as $$ begin raise notice '%'; end $$;
