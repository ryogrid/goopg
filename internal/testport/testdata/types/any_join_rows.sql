-- rows of joins on x = ANY (ARRAY[...]) and on an OR of equalities, in thousandths of the pairs
create table j1 (a int, b int); insert into j1 select i % 500, i % 7 from generate_series(1, 10000) i; analyze j1;
create table j2 (a int, b int); insert into j2 select i, i * 2 from generate_series(1, 40) i; analyze j2;
create function est(q text) returns numeric language plpgsql as $$
declare l text;
begin
  execute 'explain ' || q into l;
  return round(substring(l from 'rows=(\d+)')::numeric / 400, 1);
end $$;
select est('select * from j2, j1 where j1.a = any (array[j2.a, 3])');
select est('select * from j2, j1 where j1.a = any (array[j2.a, j2.b])');
select est('select * from j2, j1 where j1.a in (j2.a, j2.b, 77)');
select est('select * from j2, j1 where j2.b = any (array[j1.a, j1.b, null])');
select est('select * from j2, j1 where j1.a <> all (array[j2.a, j2.b])');
select est('select * from j2, j1 where j1.a not in (j2.a, j2.b)');
select est('select * from j1 where exists (select 1 from j2 where j1.a in (j2.a, j2.b, 77))');
select est('select * from j1 where exists (select 1 from j2 where j1.a = any (array[j2.a, j2.b]))');
select est('select * from j1 where not exists (select 1 from j2 where j1.a = any (array[j2.a, j2.b]))');
drop function est; drop table j1, j2;
