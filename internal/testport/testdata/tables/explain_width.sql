-- The first line of EXPLAIN has the width of the target list, from the statistics. A
-- postgres_fdw with use_remote_estimate puts it into the costs of its hash tables.
create table w (a numeric not null, b numeric, c char(25), d varchar(44), e int);
insert into w select g, g, 'x', 'y', g from generate_series(1, 10000) g;
create index on w (a);
analyze w;
create function width(q text) returns text language plpgsql as $$
declare l text;
begin
  execute 'explain ' || q into l;
  return substring(l from 'width=\d+');
end $$;
select q, width(q) from unnest(array[
  'select a, b from w', 'select a from w', 'select * from w', 'select a from w where b > 3 order by a',
  'select b from w order by b', 'select count(*), sum(b), c from w group by c', 'select c, a from w group by a, c order by c limit 3',
  'select b + 1, e from w limit 3', 'select x.b, y.c from w x join w y on x.e = y.e',
  'select x.b from w x where exists (select from w y where x.e = y.e and y.b < 100)',
  'select b from (select * from w offset 0) s', 'select 1',
  'select a from w where a = 5', 'insert into w values (1)', 'update w set b = 1']) with ordinality u(q, n) order by n;
