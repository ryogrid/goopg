-- an enum is stored as the OID of its label: what rows, arrays, indexes, defaults
-- and statistics say after the type was changed
create type en as enum ('a', 'b', 'c');
create table t (id int primary key, v en, va en[], unique (v, id));
insert into t select i, (array['a','b','c'])[i % 3 + 1]::en, array['b', null, 'c']::en[] from generate_series(1, 6) i;
create index t_va on t (va);
create index t_desc on t (v desc nulls last, id);
create index t_expr on t ((case when id > 3 then v else 'b' end));
alter type en rename value 'b' to 'bb';
select * from t order by id;
select 'b'::en;
set enable_seqscan = off;
select id from t where v = 'bb' order by id;
select id from t where v > 'a' and v < 'c' order by id;
select id, v from t order by v desc nulls last, id;
select v from t where v >= 'bb' order by v;
select count(*) from t where va = '{bb,NULL,c}';
select id from t where (case when id > 3 then v else 'b' end) = 'bb' order by 1;
select id from t where (case when id > 3 then v else 'bb' end) = 'bb' order by 1;
reset enable_seqscan;
-- many labels at one place: the numbers of all labels change
do $$ begin for i in 1..40 loop execute format('alter type en add value %L after ''a''', 'n' || i); end loop; end $$;
insert into t select 100 + i, ('n' || i)::en, array['n' || i]::en[] from generate_series(1, 40) i;
select v, id from t where id % 7 = 0 order by v, id;
set enable_seqscan = off;
select v, id from t where id % 7 = 0 order by v, id;
select id from t where v = 'n40';
select id from t where v between 'n40' and 'n38' order by id;
insert into t values (107, 'n7', null);
select min(v), max(v), min(va), max(va) from t;
select va from t where va > '{n3}' and va < '{bb}' order by va;
reset enable_seqscan;
-- rollback
begin;
alter type en rename value 'c' to 'cc';
savepoint s;
alter type en rename value 'cc' to 'ccc';
select distinct v from t where v > 'bb';
rollback to s;
select distinct v from t where v > 'bb';
insert into t values (200, 'cc', '{cc}');
rollback;
select distinct v, va from t where v > 'bb';
begin;
alter type en add value 'late';
insert into t values (201, 'late', null);
rollback;
select 'late'::en;
begin;
savepoint s;
create type fresh as enum ('x');
create table f (v fresh);
alter type fresh add value 'y';
insert into f values ('y'), ('x');
rollback to s;
create type fresh as enum ('z');
create table f (v fresh);
insert into f values ('z');
commit;
select * from f;
-- a default for the rows that exist
alter table t add column d en default 'bb', add column da en[] default '{a,bb}';
alter type en rename value 'bb' to 'b';
insert into t (id) values (300);
select id, d, da from t where id in (1, 300) order by id;
alter table t alter column d set not null;
create index on t (d, da);
select count(*) from t where d = 'b' and da = '{a,b}';
-- joins and hashing of values from rows and of constants
select count(*) from t x join (values ('b'::en), ('c')) y (v) on x.v = y.v;
select v, count(*) from t group by v having count(*) > 1 union select 'b', 0 order by 1, 2;
select t.id from t join t u on t.d = u.v and t.v = u.v order by 1;
-- an index with keys of types that are ordered in different ways
create table m (e en, i interval, t text, a int[]);
insert into m values ('c', '1 day', 'x', '{2}'), ('a', '2 days', 'y', '{1}'), ('a', '1 day', 'z', '{1,2}'), ('a', '24:00', 'a', null);
create index m1 on m (e, i, t text_pattern_ops, a);
create index m2 on m (i, e desc);
create index m3 on m using hash (e);
set enable_seqscan = off;
select e, i, t from m where e = 'a' and i = '1 day' order by t;
select e, i from m order by i, e desc;
select t from m where e = 'c';
reset enable_seqscan;
-- statistics
create table st (v en);
insert into st select (enum_range(null::en))[i % 5 + 1] from generate_series(1, 1000) i;
insert into st select unnest(enum_range(null::en));
analyze st;
alter type en rename value 'n38' to 'renamed';
select most_common_vals, histogram_bounds is null as h from pg_stats where tablename = 'st';
select attlen, attbyval, attalign, attstorage from pg_attribute where attrelid = 'st'::regclass and attname = 'v';
-- columns before others go
create table dc (a en, x int, b en[], c en, y text);
insert into dc values ('a', 1, '{b,c}', 'c', 'z'), (null, 2, null, 'b', 'y');
alter table dc drop column a;
select * from dc;
alter table dc drop column x, drop column b;
select * from dc;

-- partitions
create table l (v en, n int) partition by list (v);
create table l1 partition of l for values in ('b', 'renamed');
create table l2 partition of l for values in ('a');
create table l3 partition of l default;
alter type en rename value 'b' to 'b2';
insert into l values ('b2', 1), ('a', 2), ('renamed', 3);
select tableoid::regclass, * from l order by n;
select * from l where v = 'b2';
create table h (v en) partition by hash (v);
create table h0 partition of h for values with (modulus 2, remainder 0);
create table h1 partition of h for values with (modulus 2, remainder 1);
insert into h select unnest(enum_range(null::en));
alter type en rename value 'c' to 'c2';
select count(*) from h where v = 'c2';
select count(*) from h;
-- cursors and prepared statements
prepare p (en) as select count(*) from t where v = $1;
execute p ('c2');
begin;
declare cu cursor for select v from t where v >= 'b2' order by v, id;
fetch 1 from cu;
alter type en rename value 'c2' to 'c3';
commit;
execute p ('c2');
execute p ('c3');
-- long arrays, stored out of line
create table lo (va en[]);
insert into lo select array_agg((enum_range(null::en))[i * i % 40 + 1]) from generate_series(1, 5000) i;
select md5(va::text) as before from lo \gset
alter type en rename value 'renamed' to 'n38';
select md5(replace(va::text, 'n38', 'renamed')) = :'before', array_length(va, 1), va[5:9] from lo;
-- DDL in a function
create type fe as enum ('p', 'q');
create table ft (v fe, a fe[]);
insert into ft values ('q', '{q}');
create function ff() returns setof text language plpgsql as $$
declare s text;
begin
  return query select v::text from ft;
  begin
    execute 'alter type fe rename value ''q'' to ''qq''';
    select v || a::text into s from ft;
    return next s;
    raise exception 'x';
  exception when others then null;
  end;
  return query select v || a::text from ft;
  execute 'alter type fe rename value ''p'' to ''p1''';
  insert into ft values ('p1', '{q,p1}');
  return query select v || a::text from ft where v < 'q' or a = '{q}';
  execute 'drop table ft';
  execute 'drop type fe';
  execute 'create type fe as enum (''q'', ''p'')';
  execute 'create table ft (v fe, a fe[])';
  execute 'insert into ft values (''q'', ''{q}''), (''p'', ''{p}'')';
  return query execute 'select v || a::text from ft order by v';
end $$;
select * from ff();
drop function ff;
drop table ft;
drop type fe;

drop table t, m, st, l, h, lo, f, dc;
drop type en, fresh;
