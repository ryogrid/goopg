-- keys that are constant since they are of an outer query
create table okl (id int, k int, s text); insert into okl select i, i % 3, 'a' || i % 2 from generate_series(1, 6) i; analyze okl;
select t4.id from okl t4 where exists (select rank() over (order by t4.id) from okl t5);
select t4.id from okl t4 where exists (select count(*) from okl t5 group by t4.id);
select t4.id from okl t4 where exists (select 1 from okl t5 group by t4.id having count(*) > 1);
select t4.id from okl t4 where exists (select 1 from okl t5 order by t4.id);
select t4.id from okl t4 where exists (select 1 from okl t5 order by t4.id limit 1);
select t4.id from okl t4 where exists (select distinct t4.id from okl t5 limit 1);
select t4.id from okl t4 where exists (select distinct on (t4.id) 1 from okl t5 limit 1);
select t4.id from okl t4 where exists (select count(distinct t4.id) from okl t5 having count(*) > 1);
select t4.id from okl t4 where exists (select string_agg(t5.s, ',' order by t4.id) from okl t5 having count(*) > 1);
select t4.id, (select 1 from okl t5 group by t4.id) from okl t4 order by 1;
select t4.id, (select 1 from okl t5 order by t4.id limit 1) from okl t4 order by 1;
select t4.id, (select row_number() over (partition by t4.id) from okl t5 limit 1) from okl t4 order by 1;
select t4.id, 5 in (select row_number() over (partition by t4.id) from okl t5) from okl t4 order by 1;
select t4.id, 5 in (select 5 from okl t5 group by t4.id) from okl t4 order by 1;
select t4.id, array(select 5 from okl t5 group by t4.id) from okl t4 order by 1;
explain (verbose, costs off) select t4.id from okl t4 where exists (select rank() over (partition by t4.id) from okl t5);
