\set VERBOSITY terse
set client_min_messages = warning;
create table t (a int primary key, b int, c text);
create table s (a int, b int);
insert into t select i, i % 7, 't' || i from generate_series(1, 2000) i;
insert into s select i, i % 5 from generate_series(1, 300) i;
analyze t; analyze s;
-- a query of a WITH list that is read once becomes a part of the statement
explain (costs off) with c as (select a, b from s where b > 2) update t set c = 'u' from c where t.a = c.a;
explain (costs off) with c as (select a, b from s where b > 2) delete from t using c where t.a = c.a;
explain (costs off) with c as (select a, b from s where b > 2) insert into t select a + 5000, b, 'i' from c where a < 10;
explain (costs off) with c as (select a from s where b > 2) update t set c = 'v' where a in (select a from c);
-- not if it is read twice, volatile or MATERIALIZED
explain (costs off) with c as (select a, b from s where b > 2) update t set c = 'u' from c, c d where t.a = c.a and d.a = c.a;
explain (costs off) with c as (select a, random() from s where b > 2) delete from t using c where t.a = c.a;
explain (costs off) with c as materialized (select a, b from s where b > 2) delete from t using c where t.a = c.a;
explain (costs off) with c as not materialized (select a, b from s where b > 2) update t set c = 'u' from c, c d where t.a = c.a and d.a = c.a;
-- the target can have its name
explain (costs off) with t as (select a from s where b > 2) update t set c = 'x' from t s where t.a = s.a;
-- the rows are those from before the statement
with c as (select a, b from t where a < 6) update t set a = c.a + 10000, b = c.b + 1 from c where t.a = c.a returning t.*, c.*;
with c as (select a, b from t where a > 10000) delete from t using c where t.b = c.b and t.a > 10000 returning t.a, c.a;
with c as (select max(a) m from t) insert into t select m + 1, 0, 'n' from c returning *;
with c as (select a from t where a between 10 and 13) insert into t select a + 20000, a, c.a::text from c returning *;
with c as (select a + 1 as a, b from t where a > 20000), d as (update t set c = 'both' from c where t.a = c.a returning t.a, c.b) select * from d order by 1;
with c as (select a, b from s where a < 4) merge into t using c on t.a = c.a when matched then update set b = -1 when not matched then insert values (c.a, c.b, 'm') returning merge_action(), t.*;
select count(*), sum(a), sum(b) from t;
-- computed columns, each read by one part of the statement only
with c as (select a, a * 2 as x, a * 3 as y, a * 4 as z from s where a between 20 and 22 offset 0) update t set b = c.x from c where t.a = c.a and c.y > 0 returning t.*, c.z;
with c as (select a, a * 2 as x, a * 3 as y, a * 4 as z from s where a between 20 and 22) delete from t using c where t.a = c.a and c.y > 0 returning t.a, c.z;
with c as (select a, a * 2 as x, a * 3 as y from s where a between 20 and 22 offset 0) insert into t select a, x, 'c' from c returning *;
with c as (select a, a * 2 as x, a * 3 as y, 'z' || a as z from s where a = 22 offset 0) merge into t using c on t.a = c.a when matched and c.y > 65 then update set b = c.x returning t.*, c.z;
