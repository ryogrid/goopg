create table vt(a int, b int); insert into vt values (1,1),(2,2),(3,3),(4,4);
create view n5 as with recursive r(k) as (select min(a) from vt union all select k + 1 from r where k < (select max(a) from vt)) select k from r;
with recursive r(k) as (select 50 union select k+1 from r where k < 52) select (select count(*) from r), n5.k from n5 order by 2;
with r(k) as materialized (select 50) select (select count(*) from r), n5.k from n5 order by 2;
with recursive r(k) as (select 50 union all select k+1 from r where k < 52) select r.k, n5.k from n5, r order by 1,2;
with recursive r(k) as (select 50 union all select k+1 from r where k < 52) select * from (with recursive r(k) as (select 1 union all select k+1 from r where k < 2) select k, (select count(*) from r) from r) s, r x order by 1,2,3;
with recursive r(k) as (select 50 union all select k+1 from r where k < 52) select (select count(*) from r), k from (with recursive r(k) as (select 1 union all select k+1 from r where k < 5) select k from r) s order by 2;
create view w5 as with r as materialized (select a from vt) select a from r;
with r as materialized (select 50 as a from generate_series(1,2)) select (select count(*) from r), a from w5 order by 2;
-- a function whose query stands in the plan
create function fr() returns setof int language sql stable as 'with r as materialized (select a from vt) select a from r';
with r as materialized (select 50 as a from generate_series(1,2)) select (select count(*) from r), f from fr() f order by 2;
-- two references to a view have rows of their own
create view w6 as with r as materialized (select random() as x) select x from r;
select x.x = y.x as same from w6 x, w6 y;
with r as materialized (select random() as x) select x.x = y.x as same from r x, r y;
-- one declaration that is planned twice
with r as materialized (select random() as x) select x from r except select x from r;
