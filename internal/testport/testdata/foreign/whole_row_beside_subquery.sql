-- P18-115: the whole row of a relation in a pushed join, below a projection
create extension postgres_fdw;
do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); end $$;
create user mapping for public server s options (user 'postgres');
create type pt as (x int, y text);
create table ra (id int, k int, p pt);
insert into ra values (1, 1, '(1,a)'), (2, 1, '(2,b)'), (3, 2, null), (4, 9, '(4,d)');
analyze ra;
create foreign table a (id int, k int, p pt) server s options (table_name 'ra', use_remote_estimate 'true');
create foreign table v (id int, k int, g int generated always as (k * 2) virtual) server s options (table_name 'ra', use_remote_estimate 'true');
create table part (id int, k int) partition by list (k);
create foreign table part1 partition of part for values in (1) server s options (table_name 'r1');
create foreign table part2 partition of part for values in (2) server s options (table_name 'r2');
create table r1 (id int, k int);
create table r2 (id int, k int);
insert into r1 values (1, 1), (2, 1);
insert into r2 values (3, 2), (4, 2);
analyze r1; analyze r2;

-- each row its own values, and none for a row that the outer join made
select t1, t3.id from a t2 left join a t1 on t1.k = t2.id join (select id, (p).x from a) t3 on t2.id = t3.id order by t3.id, t1.id;
select string_agg(t1::text, ' ' order by t2.id, t1.id), count(t1), count(*) from a t2 left join a t1 on t1.k = t2.id join (select id, (p).x from a) t3 on t2.id = t3.id;
select count(t1) from a t2 left join a t1 on t1.k = t2.id join (select id, (p).x from a) t3 on t2.id = t3.id;
select t1.id, count(t1) from a t2 left join a t1 on t1.k = t2.id join (select id, (p).x from a) t3 on t2.id = t3.id group by t1.id order by t1.id;
select array_agg(t1), array_agg(t3.id) from a t1 join (select id, (p).x from a) t3 on t1.id = t3.id;
select array_agg(t1), array_agg(t2), array_agg(t3.id) from a t1 join a t2 on t1.id = t2.id join (select id, (p).x from a) t3 on t1.id = t3.id;
select array_agg(t1) from a t1 join (select id, g from v) t3 on t1.id = t3.id;
select t1, t3.id from a t1 join (select id, (p).x from a) t3 on t1.id = t3.id order by t1.id for update of t1;
set enable_partitionwise_join = on;
select t1, t2.id from part t1 join part t2 on t1.id = t2.id and t1.k = t2.k order by t2.id;
select array_agg(t1 order by t1.id), count(t2) from part t1 left join (select id, k, k + 1 as n from part) t2 on t1.id = t2.id and t1.k = t2.k;

-- a changed row
begin;
update a t1 set k = t1.k + 10 from a t2 join (select id, (p).x from a) t3 on t2.id = t3.id where t1.id = t2.id returning t2, t1.id, t1.k;
rollback;
