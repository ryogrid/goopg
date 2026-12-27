-- a hash table that Gather builds for its workers keeps the rows with a NULL key
create schema rn; set search_path=rn; create table a (id int, k int, v int, s text) partition by list (k); create table a1 partition of a for values in (0,1); create table a2 partition of a for values in (2,3); create table a3 partition of a default;
insert into a values (1,0,1,'a'),(2,1,null,'b'),(3,1,2,null),(4,2,2,'c'),(5,null,3,'a'),(6,3,null,null),(7,3,3,'ab'),(8,4,0,''),(9,null,null,'b'),(10,2,2,'c');
create table c (id int, k int, v int) partition by range (id); create table c1 partition of c for values from (minvalue) to (4); create table c2 partition of c for values from (4) to (maxvalue);
insert into c values (1,1,1),(2,null,2),(3,3,null),(4,3,1),(5,1,5),(11,0,0); analyze a; analyze c;
set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set min_parallel_table_scan_size = 0; set max_parallel_workers_per_gather = 2;
select t1.id as k from a t1 join (select t3.id as k, t3.id as k1, t3.id as k2, t3.id as k3 from c t3 left join a t4 on t3.v = t4.id where t3.id = t3.id union all select t5.id, t5.id, t5.id, t5.id from a t5 right join a t6 on t5.id = t6.id) t2 on t1.id = t2.k order by 1;
select t2.k from (select t3.id as k, t3.id as k1, t3.id as k2, t3.id as k3 from c t3 left join a t4 on t3.v = t4.id where t3.id = t3.id union all select t5.id, t5.id, t5.id, t5.id from a t5 right join a t6 on t5.id = t6.id) t2 order by 1;
select t3.id from c t3 left join a t4 on t3.v = t4.id where t3.id = t3.id order by 1;
select t2.k from (select t3.id as k, t3.id as k1 from c t3 left join a t4 on t3.v = t4.id union all select t5.id, 1 from a t5 full join a t6 on t5.v = t6.id) t2 order by 1;
set client_min_messages=warning; drop schema rn cascade;
