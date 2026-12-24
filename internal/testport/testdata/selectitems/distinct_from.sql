-- See TestPort_SelectItems. The right side of IS DISTINCT FROM is an a_expr.
create temp table a (id int, k int, b bool); insert into a values (1,0,true),(2,1,null),(3,null,false),(4,2,true);
select id, k is distinct from case when id > 2 then 1 end, k is not distinct from case id when 2 then 1 else 0 end from a order by 1;
select id, b is distinct from id < 3, b is not distinct from id between 1 and 3 from a order by 1;
select id, b is distinct from id in (1, 2), b is distinct from exists (select 1), k is distinct from (select 1) from a order by 1;
select id, k is distinct from 1 and true, k is distinct from null or id = 1, k is distinct from (1 + 1) * 1 - 1 from a order by 1;
select id, b is distinct from not true from a;
select id from a where k is distinct from nullif(id, 2) and k is distinct from coalesce(null, 7) order by 1;
select k is distinct from true from a;
select k is distinct from id < 3 from a;
select id is distinct from 1 is null from a;
select '1' is distinct from id, k is distinct from '0' from a order by id;
select id::int8 is distinct from k::int2, id is distinct from 1.0, null is distinct from null from a order by id;
select k is distinct from date '2000-01-01' from a;
