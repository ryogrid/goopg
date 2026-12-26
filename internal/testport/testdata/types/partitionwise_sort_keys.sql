create table o(oid int, cust int) partition by hash(oid); create table o1 partition of o for values with (modulus 2, remainder 0);create table o2 partition of o for values with (modulus 2, remainder 1);
create table i(oid int, line int, qty int) partition by hash(oid); create table i1 partition of i for values with (modulus 2, remainder 0);create table i2 partition of i for values with (modulus 2, remainder 1);
insert into o select g, g%7 from generate_series(1,5000) g; insert into i select g%5000, g%3, g from generate_series(1,20000) g; analyze o; analyze i;
set enable_partitionwise_join=on; set enable_partitionwise_aggregate=on; set max_parallel_workers_per_gather=0;
explain (verbose, costs off) SELECT i.line, sum(i.qty * o.cust) FROM o JOIN i ON i.oid = o.oid GROUP BY i.line ORDER BY 2 DESC;
explain (verbose, costs off) SELECT i.line, sum(i.qty * o.cust), max(o.cust) m FROM o JOIN i ON i.oid = o.oid GROUP BY i.line having count(*) > 3 ORDER BY 3, sum(i.qty * o.cust), 1;
SELECT i.line, sum(i.qty * o.cust), max(o.cust) m FROM o JOIN i ON i.oid = o.oid GROUP BY i.line having count(*) > 3 ORDER BY 3, sum(i.qty * o.cust), 1;
create table t1(a int); create table t2(a int); insert into t1 select g%300 from generate_series(1,3000) g; insert into t2 select g%200 from generate_series(1,2000) g; analyze t1; analyze t2;
explain select * from t1,t2 where t1.a is not distinct from t2.a; explain select * from t1,t2 where t1.a is distinct from t2.a;
