-- TPC-H Q18, Q18 without customer, Q12 and Q4, then forms of Q18 and Q12 that
-- leave more to the shards (README.md). Q18 asks for more than 300 pieces
-- in an order. An interval is written '1 year', not '1' year: goopg up to 4ce52a7fd
-- computes the second form on the coordinator for each row, which
-- keeps the joins of Q12 and Q4 there.
\echo === Q18
:run select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, sum(l_quantity) from customer, orders, lineitem where o_orderkey in (select l_orderkey from lineitem group by l_orderkey having sum(l_quantity) > 300) and c_custkey = o_custkey and o_orderkey = l_orderkey group by c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice order by o_totalprice desc, o_orderdate limit 100;
\echo === Q18 without customer
:run select o_custkey, o_orderkey, o_orderdate, o_totalprice, sum(l_quantity) from orders, lineitem where o_orderkey in (select l_orderkey from lineitem group by l_orderkey having sum(l_quantity) > 300) and o_orderkey = l_orderkey group by o_custkey, o_orderkey, o_orderdate, o_totalprice order by o_totalprice desc, o_orderdate limit 100;
\echo === Q12
:run select l_shipmode, sum(case when o_orderpriority = '1-URGENT' or o_orderpriority = '2-HIGH' then 1 else 0 end) as high_line_count, sum(case when o_orderpriority <> '1-URGENT' and o_orderpriority <> '2-HIGH' then 1 else 0 end) as low_line_count from orders, lineitem where o_orderkey = l_orderkey and l_shipmode in ('MAIL', 'SHIP') and l_commitdate < l_receiptdate and l_shipdate < l_commitdate and l_receiptdate >= date '1994-01-01' and l_receiptdate < date '1994-01-01' + interval '1 year' group by l_shipmode order by l_shipmode;
\echo === Q4
:run select o_orderpriority, count(*) as order_count from orders where o_orderdate >= date '1993-07-01' and o_orderdate < date '1993-07-01' + interval '3 months' and exists (select * from lineitem where l_orderkey = o_orderkey and l_commitdate < l_receiptdate) group by o_orderpriority order by o_orderpriority;
\echo === Q18 by order_qty
:run with big as materialized (select * from orders, order_qty where qty > 300 and o_orderkey = l_orderkey) select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from customer, big where c_custkey = o_custkey order by o_totalprice desc, o_orderdate limit 100;
\echo === Q12 with the join in a CTE
:run with j as materialized (select l_shipmode, o_orderpriority from orders, lineitem where o_orderkey = l_orderkey and l_shipmode in ('MAIL', 'SHIP') and l_commitdate < l_receiptdate and l_shipdate < l_commitdate and l_receiptdate >= date '1994-01-01' and l_receiptdate < date '1994-01-01' + interval '1 year') select l_shipmode, sum(case when o_orderpriority = '1-URGENT' or o_orderpriority = '2-HIGH' then 1 else 0 end) as high_line_count, sum(case when o_orderpriority <> '1-URGENT' and o_orderpriority <> '2-HIGH' then 1 else 0 end) as low_line_count from j group by l_shipmode order by l_shipmode;
