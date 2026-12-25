-- shard 1
create table w.ft (id int, v int, g int generated always as (v * 2) stored, s text);
-- coordinator
set search_path = w;
create foreign table ft (id int, v int, g int generated always as (v * 2) stored, s text) server s1;
create table lt (id int, v int, g int generated always as (v * 2) stored, s text);
create table log (n serial, t text, o text, w text);
create function note() returns trigger language plpgsql as $$ begin
  insert into log (t, o, w) values (tg_table_name || tg_when, old::text, new::text); return new; end $$;
create trigger b before update on ft for each row execute function note();
create trigger b before update on lt for each row execute function note();
create trigger a after update on ft for each row execute function note();
create trigger a after update on lt for each row execute function note();
insert into ft values (1, 1), (2, 2);
insert into lt values (1, 1), (2, 2);
update ft set v = 5 where id = 1 returning *;
update lt set v = 5 where id = 1 returning *;
update ft set s = 'x' where id = 1 returning *;
update ft set s = 'y' from (values (1)) q (i) where id = i;
select * from ft;
select * from log;
