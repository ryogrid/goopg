-- the merged column of USING and NATURAL JOIN in a condition above foreign tables
set client_min_messages=warning;
create extension postgres_fdw;
DO $$ BEGIN
  EXECUTE format('CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', current_setting('port'), current_database());
  EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user %L, password_required ''false'')', current_user);
END $$;
create table rma(id int, k int); create table rmb(k int, w int); create table rmc(k int, v int);
insert into rma values (1, 1), (2, 2), (3, null), (4, 4);
insert into rmb values (2, 20), (5, 50), (null, 7);
insert into rmc values (2, 200), (4, 400), (5, 500), (6, 600), (null, 9);
create foreign table ma(id int, k int) server lb options (table_name 'rma');
create foreign table mb(k int, w int) server lb options (table_name 'rmb');
create foreign table mc(k int, v int) server lb options (table_name 'rmc');
create view mbv as select * from mb;
create function mbf() returns table (k int, w int) language sql as 'select k, w from mb';
create function ask(q text) returns text language plpgsql as $$
declare r record; res text := '';
begin
  for r in execute 'with mbc as (select * from mb), mbm as materialized (select k, w from mb) ' || q loop
    res := res || r::text;
  end loop;
  return res;
exception when others then return sqlerrm;
end $$;
create table item(n int, b text);
insert into item values (1, 'mb b'), (2, 'mbv b'), (3, '(select * from mb) b'), (4, '(select k, max(w) w from mb group by k) b'),
  (5, '(values (2, 20), (5, 50), (null, 7)) b(k, w)'), (6, 'mbc b'), (7, 'mbm b'), (8, 'mbf() b'), (9, 'mb b(k, w)'),
  (10, '(mb b left join (select 5 z) zz on b.w = zz.z)');
create table cond(c text);
insert into cond values ('k > 1'), ('k is null'), ('k = 5 or k = 2'), ('a.id is null and k is not null'), ('w > 5 and k >= 1');
\pset format unaligned
\pset tuples_only on
-- each kind of FROM item on both sides of a table
select n, jt, c, string_agg(ask(format(f, jt, b, c)), ' | ' order by f)
  from item, cond, unnest(array['full', 'left', 'right', 'inner']) jt,
    unnest(array['select k, id, w from ma a %s join %s using (k) where %s order by 1, 2, 3',
      'select k, id, w from ma a natural %s join %s where %s order by 1, 2, 3',
      'select k, id, w from %2$s %1$s join ma a using (k) where %3$s order by 1, 2, 3',
      'select k, id, w from %2$s natural %1$s join ma a where %3$s order by 1, 2, 3']) f
  group by n, jt, c order by n, jt, c;
-- merged columns of merged columns
select n, j1, j2, c, string_agg(ask(format(f, j1, b, j2, c)), ' | ' order by f)
  from item, unnest(array['full', 'left', 'right']) j1, unnest(array['full', 'left', 'right']) j2, unnest(array['k > 1', 'k is null', 'k = 4']) c,
    unnest(array['select k, id, w, v from (ma a %s join %s using (k)) %s join mc c using (k) where %s order by 1, 2, 3, 4',
      'select k, id, w, v from mc c %3$s join (ma a %1$s join %2$s using (k)) using (k) where %4$s order by 1, 2, 3, 4',
      'select k, count(id), count(w), count(v) from %2$s %1$s join ma a using (k) %3$s join mc c using (k)
         where exists (select 1 from mc d where d.k = k) and %4$s group by k order by 1']) f
  where n < 10 group by n, j1, j2, c order by n, j1, j2, c;
