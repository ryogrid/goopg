-- %TYPE with schemas, tableoid of OLD and NEW, errors of assignments to parts
create temp table tt(a int, b text); create table two8(q1 int8, q2 int8);
do $$ declare x pg_temp.tt%rowtype; y pg_temp.tt.b%type; z pg_catalog.pg_class%rowtype; begin raise notice '% %', x, pg_typeof(y); end $$;
do $$ declare q nosuch.a.b%type; begin end $$;
do $$ declare q other.public.two8%rowtype; begin end $$;
create table m(f1 int); create function tg() returns trigger language plpgsql as $$ begin raise notice 'old.tableoid = % new.tableoid = %', old.tableoid::regclass, new.tableoid::regclass; raise notice '%', pg_typeof(new.tableoid); if tg_op = 'DELETE' then return old; end if; return new; end $$;
create trigger t after insert or update or delete on m for each row execute function tg();
insert into m values (1); update m set f1 = 2; delete from m;
do $$ declare c two8; a int[]; begin c.q1.x := 1; end $$;
do $$ declare c two8; begin c.q1[1] := 1; end $$;
do $$ declare c two8; begin c.zz[1] := 1; end $$;
do $$ declare x int; begin x[1] := 1; end $$;
drop table tt, two8, m; drop function tg;
