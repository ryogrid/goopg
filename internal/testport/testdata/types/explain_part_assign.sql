-- EXPLAIN of an assignment to a part of a column.
create type jc as (j jsonb, n int, a int[]); create domain jcd as jc check ((value).n > 0); create table jt2(c jc, a jsonb[], i int[], d jc[], e jcd, f jsonb);
explain (verbose, costs off) update jt2 set i[1] = 2;
explain (verbose, costs off) update jt2 set i[1:2] = '{1,2}', a[1] = '2';
explain (verbose, costs off) update jt2 set i[:2] = '{1,2}', i[3:] = '{4}';
explain (verbose, costs off) update jt2 set c.n = 2;
explain (verbose, costs off) update jt2 set c.n = 2, c.a[3] = 4;
explain (verbose, costs off) update jt2 set d[1].n = 2, e.n = 5;
explain (verbose, costs off) update jt2 set d[1].a[2] = 3, c.j['x'] = '1', f['a']['b'] = '2', f[1] = to_jsonb(3);
drop table jt2; drop domain jcd; drop type jc;
