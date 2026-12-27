-- ALTER TYPE ... RENAME VALUE changes the constants in stored expressions.
create type en as enum ('a', 'b', 'c');
create type other as enum ('a', 'b');
create type p as (x en, y int);
create type er as range (subtype = en);
create domain d as en default 'a' check (value <> 'c');
create table t (id int, v en default 'a', w en default 'a'::en, tx text default 'a', x other default 'a',
  va en[] default '{a,b}', g bool generated always as (v = 'a') stored,
  constraint c1 check (v <> 'c'), constraint c2 check (v in ('a', 'b')), constraint c3 check (tx <> 'c'),
  constraint c4 check (case when v = 'a' then 'a'::text else tx end is not null),
  constraint c5 check (v is distinct from 'c'), constraint c6 check (x <> 'b'));
create index ip on t (id) where v = 'a';
create index ie on t ((v = 'a'));
create index ic on t ((case when id = 1 then 'a'::en else 'b' end));
create statistics st on (v = 'a'), id from t;
create policy po on t using (v = 'a') with check (v <> 'c');
create function trg() returns trigger language plpgsql as $$ begin raise notice 'trigger %', new.v; return new; end $$;
create trigger tr before insert on t for each row when (new.v = 'a') execute function trg();
create table t2 (id int, a p default '("a",1)', b en[] default array['a','b']::en[], r er default '[a,b)',
  m er_multirange default '{[a,a],[c,c]}', z d);
create table l (v en, n int) partition by list (v);
create table la partition of l for values in ('a');
create table pk (v en) partition by list ((v = 'a'));
create table pk1 partition of pk for values in (true);
create table log (v en, n int, tx text);
create policy p2 on log using (exists (select 1 from t where t.v = log.v and t.v <> 'a'));
create rule ru as on insert to log where new.v = 'a' do also insert into la values ('a', new.n);
create function f(p en default 'a') returns en language sql as $$ select p $$;
create function fb(p en) returns text language sql
  begin atomic select case p when 'a' then 'a' else 'other' end; end;
create function fi(n int) returns void language sql
  begin atomic insert into la values ('a', n); update la set v = 'a' where v = 'a'; end;
-- The views: v2 has the text 'a' where v1 has the label.
create view v1 as select id, v, tx from t where v = 'a';
create view v2 as select id, v, tx from v1 where tx = 'a';
create view v3 as select id, 'a'::text as tt, v = 'a' as isa, coalesce(v, 'a') co, nullif(v, 'a') n,
  greatest(v, 'a') g, array['a', v] ar, case v when 'a' then 1 end c, row(v, 1)::p = '("a",1)'::p r,
  (select max(v) from t where v <> 'a') m, enum_range('a', v) e from t where v between 'a' and 'b' order by v = 'a';
create view v4 as select v from t union select 'a' union all values ('b'::en), ('a');
create view v5 as with q as (select * from t where v = 'a') select q.id from q join t on q.v = 'a'
  where (q.v, 1) in (('a', 1)) group by q.id having max(q.v) = 'a';
create materialized view mv as select id from t where v = 'a';
begin;
alter type en rename value 'a' to 'x';
select pg_get_viewdef('mv'::regclass);
rollback;
select pg_get_viewdef('mv'::regclass);
alter type en rename value 'a' to 'A "q", \z''';
\d t
\d t2
\d+ pk
select pg_get_viewdef('v1'::regclass), pg_get_viewdef('v2'::regclass);
select pg_get_statisticsobjdef(oid) from pg_statistic_ext;
select pg_get_functiondef('f'::regproc);
select pg_get_constraintdef(oid) from pg_constraint where contypid = 'd'::regtype;
insert into t (id) values (1);
insert into t (id, v) values (2, 'b'), (3, 'c');
insert into t (id, v) values (2, 'b');
insert into t (id, tx) values (3, 'c');
insert into t2 (id) values (1);
insert into l values ('A "q", \z''', 2);
insert into pk values ('A "q", \z''');
insert into pk values ('b');
select f(), fb(f()), fb('b');
select pg_get_expr(polqual, polrelid) like '%''A "q", \z''''''%' from pg_policy where polname = 'p2';
select fi(7);
select * from t order by id;
select * from t2;
select * from v1;
select * from v2;
select * from v3;
select * from v4 order by 1;
select * from v5;
refresh materialized view mv;
select * from mv;
select * from l;
