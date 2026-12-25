create schema uac; set search_path = uac;
create extension if not exists postgres_fdw;
do $$ begin
  execute format('create server uacs foreign data wrapper postgres_fdw options (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  execute format('create user mapping for current_user server uacs options (user %L)', current_user);
end $$;
create table l (id int, k int, v numeric, t text, c varchar(5));
insert into l values (1, 100, 1.5, 'one', 'o'), (2, 200, 2.25, 'two', 't'), (3, 300, 3.125, 'three', 'th'), (null, 400, null, null, null);
create foreign table ft (id int, k int, v numeric, t text, c varchar(5)) server uacs options (schema_name 'uac', table_name 'l');
create foreign table fb (id bigint, k smallint, v numeric(10,1), t varchar(3), c text) server uacs options (schema_name 'uac', table_name 'l2');
create table l2 (id bigint, k smallint, v numeric(10,1), t varchar(3), c text);
insert into l2 values (11, 7, 11.5, 'abc', 'cc'), (12, 8, 12.5, 'def', 'dd');
create table p (id int, k int, v numeric) partition by range (id);
create foreign table p1 partition of p for values from (minvalue) to (2) server uacs options (schema_name 'uac', table_name 'l3');
create foreign table p2 partition of p for values from (2) to (maxvalue) server uacs options (schema_name 'uac', table_name 'l4');
create table l3 (id int, k int, v numeric); insert into l3 values (0, 10, 0.5), (1, 20, 1.5);
create table l4 (id int, k int, v numeric); insert into l4 values (2, 30, 2.5), (3, 40, 3.5);
-- the name of another column, no name of a column, the same name, no conversion
select t1.k from (select t2.id as k from ft t2 union all select 1::bigint) t1 order by 1;
select t1.z from (select t2.id as z from ft t2 union all select 1::bigint) t1 order by 1;
select t1.id from (select t2.id from ft t2 union all select 1::bigint) t1 order by 1;
select t1.k from (select t2.id as k from ft t2 union all select 1) t1 order by 1;
select t1.k from (select t2.id::bigint as k from ft t2 union all select 1::bigint) t1 order by 1;
select t2.id as k from ft t2 union all select 1::bigint order by 1;
select sum(k), count(*), count(k) from (select t2.id as k from ft t2 union all select 1::bigint) t1;
-- only one of several outputs is read
select t1.b from (select id a, k b, v c, t d from ft union all select id, k, v, t from fb) t1 order by 1;
select t1.a from (select id a, k b, v c, t d from ft union all select id, k, v, t from fb) t1 order by 1;
select t1.d, t1.c from (select id a, k b, v c, t d from ft union all select id, k, v, t from fb) t1 order by 1, 2;
select t1.c from (select id a, k b, v c, t d from fb union all select id, k, v, t from ft) t1 order by 1;
select t1.t from (select c t, t c from fb union all select c, t from ft) t1 order by 1;
select t1.x from (select k + id x, id k from ft union all select id, k from fb) t1 order by 1;
select t1.k from (select k + id x, id k from ft union all select id, k from fb) t1 order by 1;
-- a condition, an order, a limit
select t1.k from (select id k, k id from ft union all select id, k from fb) t1 where t1.k > 1 order by 1;
select t1.k from (select id k, k id from ft union all select id, k from fb) t1 where t1.id > 7 order by t1.id;
select t1.k from (select id k, k id from ft union all select id, k from fb) t1 order by t1.id desc limit 3;
select t1.k from (select id k, k id from ft union all select id, k from fb) t1 where t1.k is null;
select t1.k from (select id k, k id from ft union all select id, k from fb order by 2 desc limit 4) t1 order by 1;
select t1.k from ((select id k, k id from ft order by k limit 2) union all select id, k from fb) t1 order by 1;
select t1.k from ((select distinct on (v) id k, k id from ft order by v, k) union all select id, k from fb) t1 order by 1;
select distinct t1.k from (select id k, k id from ft union all select id, k from fb) t1 order by 1;
select t1.k, count(*) from (select id k, k id from ft union all select id, k from fb union all select id, id from ft) t1 group by t1.k order by 1;
-- joins
select t1.k, x.t from (select id k, k id from ft union all select id, k from fb) t1 join ft x on x.id = t1.k order by 1;
select t1.id, x.t from (select id k, k id from ft union all select id, k from fb) t1 left join ft x on x.id = t1.k order by 1;
select x.id, t1.k from ft x left join (select id k, k id from ft union all select id, k from fb) t1 on t1.id = x.k order by 1;
select x.id from ft x where exists (select from (select id k, k id from ft union all select id, k from fb) t1 where t1.k = x.id) order by 1;
select x.id, (select max(t1.id) from (select id k, k id from ft union all select id, k from fb) t1 where t1.k = x.id) from ft x order by 1;
select x.id, y.q from ft x, lateral (select t1.id + x.id q from (select id k, k id from ft union all select id, k from fb) t1 where t1.k = x.id) y order by 1;
select a.k from (select f.id k, g.k id from ft f join fb g on f.id < g.id union all select id, k from fb) a order by 1;
-- nested ones
select t1.k from (select id k, k id from ft union all select k, id from ft union all select id, k from fb) t1 order by 1;
select t1.k from (select id k, k id from ft union all (select id, k from fb union all select k, id from ft)) t1 order by 1;
select t1.k from (select * from (select id k, k id from ft union all select k, id from ft) i union all select id, k from fb) t1 order by 1;
select t1.k from (select i.id as k, i.k as id from (select id k, k id from ft union all select id, k from fb) i union all select v, v from ft) t1 order by 1;
-- partitions of foreign tables
select t1.k from (select id k, k id from p union all select id, k from fb) t1 order by 1;
select t1.id from (select id k, k id from p union all select id, k from fb) t1 where t1.k > 1 order by 1;
select t1.k, q.id from (select id k, k id from p union all select id, k from fb) t1 join p q on q.id = t1.k order by 1;
select t1.v from (select id v, v id from p union all select v, id from p) t1 order by 1;
-- other set operations, WITH and views
select t1.k from (select id k, k id from ft union select id, k from fb) t1 order by 1;
select t1.k from (select id k, k id from ft except select id, k from fb) t1 order by 1;
with t1 as (select id k, k id from ft union all select id, k from fb) select k from t1 order by 1;
create view w as select id k, k id from ft union all select id, k from fb;
select k from w order by 1;
select sum(k), max(id) from w;
prepare q(bigint) as select k from w where id > $1 order by 1; execute q(100);
set client_min_messages = warning; drop schema uac cascade; drop server uacs cascade;
