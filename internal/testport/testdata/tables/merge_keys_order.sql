-- A merge join reads its inputs in the order of all its keys, whatever their types.
create table mk (g int, f float4, d float8, i interval, t time, n inet, m money, b int);
insert into mk select g, (array[0.0, '-0.0', 1.5, 'NaN', null]::float4[])[g % 5 + 1],
  (array['-0.0', 0.0, 2.5, 'Infinity', 'NaN']::float8[])[g % 5 + 1],
  (array['1 day', '24:00', '1 mon', '30 days', null]::interval[])[g % 5 + 1],
  (array['10:00', '11:00', null]::time[])[g % 3 + 1],
  (array['10.0.0.1', '10.0.0.1/32', '10.0.0.0/8']::inet[])[g % 3 + 1], (g % 4)::text::money, g % 7
from generate_series(1, 60) g;
analyze mk;
set enable_hashjoin = off;
set enable_nestloop = off;
set max_parallel_workers_per_gather = 0;
explain (costs off) select count(*) from mk x join mk y on x.b = y.b and x.f = y.f and x.g = y.g;
select count(*), sum(x.g * y.g) from mk x join mk y on x.b = y.b and x.f = y.f and x.g = y.g;
select count(*), sum(x.g * y.g) from mk x join mk y on x.b = y.b and x.f = y.f;
select count(*), sum(x.g * y.g) from mk x join mk y on x.b = y.b and x.d = y.d and x.f = y.f;
select count(*), sum(x.g * y.g) from mk x join mk y on x.b = y.b and x.i = y.i and x.t = y.t;
select count(*), sum(x.g * y.g) from mk x join mk y on x.t = y.t and x.i = y.i;
select count(*), sum(x.g * y.g) from mk x join mk y on x.b = y.b and x.n = y.n and x.m = y.m;
select count(*), sum(x.g * y.g) from mk x join mk y on x.m = y.m and x.n = y.n and x.f = y.f;
select count(*), sum(x.g) from mk x left join mk y on x.b = y.b and x.f = y.f and x.g = y.g + 1;
select count(*), sum(x.g), sum(y.g) from mk x full join mk y on x.b = y.b and x.d = y.d and x.f = y.f and x.g = y.g + 5;
drop table mk;
