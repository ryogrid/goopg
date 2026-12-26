-- Window functions over partitions that do not fit in work_mem.
create function lines(q text) returns setof text language plpgsql as $$
declare l text;
begin
  for l in execute 'explain (analyze, costs off, timing off, summary off, buffers off) ' || q loop
    return next regexp_replace(regexp_replace(l, '(Maximum Storage|Memory|Disk): \d+', '\1: N', 'g'), 'quicksort|external merge|external sort', 'sort');
  end loop;
end $$;
select lines('select sum(n) over () from generate_series(1, 10) a(n)');
select lines('select row_number() over () from generate_series(1, 20000) a(n) limit 3');
select lines('select count(*) over (order by n) from generate_series(1, 20000) a(n) limit 3');
set work_mem = '64kB';
select lines('select sum(n) over () from generate_series(1, 5000) a(n)');
select lines('select row_number() over () from generate_series(1, 5000) a(n)');
select lines('select lag(n) over (order by n), rank() over (order by n) from generate_series(1, 5000) a(n)');
select lines('select ntile(3) over (order by n) from generate_series(1, 5000) a(n)');
select lines('select sum(n) over (partition by m) from (select n < 3 as m, n from generate_series(1, 5000) a(n)) t');
select lines('select sum(n) over (partition by m) from (select n / 10 as m, n from generate_series(1, 5000) a(n)) t');
select lines('select sum(n) over (order by n rows between 5 preceding and 5 following) from generate_series(1, 5000) a(n)');
select lines('select * from (select n, row_number() over (order by n) r from generate_series(1, 5000) a(n)) t where r < 3');
create table w as select g % 7 as p, g / 3 as o, g as id, (g * 37) % 101 as v, nullif(g % 5, 0) as x, repeat(chr(97 + g % 26), g % 30) as t
  from generate_series(1, 3000) g;
analyze w;
create function sum_of(funcs text, win text) returns text language plpgsql as $$
declare r text;
begin
  execute format('select md5(string_agg(s::text, ''|'' order by id)) || '' '' || count(*) from (select id, row(%s) as s from w window z as (%s)) q', funcs, win) into r;
  return r;
exception when others then return sqlstate || ' ' || sqlerrm;
end $$;
select k, f, sum_of(k, 'partition by p order by ' || o || ' ' || f)
from (values ('sum(v) over z, count(x) over z, min(t) over z, max(v) over z filter (where true)'),
             ('first_value(v) over z, last_value(t) over z, nth_value(v, 3) over z, nth_value(v, x) over z'),
             ('avg(v) over z, sum(v) filter (where x > 2) over z, string_agg(x::text, '','') over z')) k(k),
     (values ('id', ''), ('id', 'rows unbounded preceding'), ('id', 'rows between 3 preceding and 2 following'),
             ('id', 'rows between 2 following and 5 following'), ('id', 'rows between 5 preceding and 2 preceding'),
             ('id', 'rows between current row and unbounded following'),
             ('id', 'rows between 4 preceding and 4 following exclude current row'),
             ('id', 'range between 20 preceding and 15 following'), ('id desc', 'range between 20 preceding and 15 following exclude ties'),
             ('id', 'range between 20 following and 45 following'), ('id', 'range between 45 preceding and 20 preceding'),
             ('id', 'range between unbounded preceding and unbounded following'),
            
             ('id', 'groups between 1 preceding and 2 following'), ('id', 'groups between 1 following and 2 following'),
             ('id', 'groups between 3 preceding and 1 preceding')) f(o, f)
order by 1, 2, o;
create view peers as select k, f, sum_of(k, 'partition by p order by o / 9 ' || f) as r
from (values ('sum(v) over z, count(x) over z, min(t) over z, max(v) over z'),
             ('rank() over z, dense_rank() over z, percent_rank() over z, cume_dist() over z')) k(k),
     (values (''), ('range between current row and unbounded following'), ('range current row'), ('groups current row'),
             ('range between unbounded preceding and current row exclude group'),
             ('range between unbounded preceding and unbounded following exclude ties'),
             ('groups between 1 preceding and 2 following'), ('groups between 1 following and 2 following'),
             ('groups between 3 preceding and 1 preceding exclude group'), ('groups between 3 preceding and 1 following exclude ties'),
             ('range between 2 preceding and 1 following exclude group'), ('range between 1 following and 3 following')) f(f);
select * from peers order by 1, 2;
select sum_of('row_number() over z, ntile(4) over z, ntile(x) over z, lag(v) over z, lead(t, 2) over z, lag(v, 3, -1) over z, lead(v, x, 7) over z, lag(v, -2) over z', 'partition by p order by id');
select sum_of('row_number() over z, ntile(5000) over z, lag(v, 2999) over z, lead(t, 2900, ''none'') over z, lag(t, x) over z', 'order by id');
select sum_of('ntile(0) over z', 'order by id'), sum_of('nth_value(v, 0) over z', 'order by id'), sum_of('ntile(null) over z', 'order by id');
select sum_of('sum(v) over z', 'order by id rows -1 preceding'), sum_of('sum(v) over z', 'order by id rows null preceding');
select sum(v) over (order by id rows -1 preceding) from w where false;
-- The file goes away with the statement or the cursor.
begin;
declare c cursor for select n, sum(n) over () from generate_series(1, 5000) n;
fetch 2 from c;
select count(*) > 0 as files from pg_ls_dir('base/pgsql_tmp', true, false);
close c;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
declare c cursor for select n, ntile(2) over () from generate_series(1, 5000) n;
fetch 2 from c;
commit;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
select sum(1 / (4000 - n)) over (order by n), ntile(3) over (order by n) from generate_series(1, 5000) n;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
set statement_timeout = 300;
select count(pg_sleep(0.001)) from (select sum(n) over () from generate_series(1, 5000) n) x;
reset statement_timeout;
select count(*) as files from pg_ls_dir('base/pgsql_tmp', true, false);
reset work_mem;
select * from peers order by 1, 2;
select id, lag(id, null) over (order by id), nth_value(id, 2) over (order by id groups between 1 preceding and 1 following exclude current row),
  sum(id) over (partition by p order by id desc nulls first range between unbounded preceding and 7 following) from w where id < 20 order by id;
