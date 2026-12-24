create function imm(int,int default 3) returns int language sql immutable as 'select $1';
create table a1(a int, b int default 1+2*3, t text, d date, c varchar(9), constraint ck check (a+1 > b*2 and (t is null or t like 'x%')), constraint ck2 check (a between 1 and 5 or not (b in (1,2,3))), g int generated always as (a*2+b) stored);
create index i1 on a1((a+1));
create index i2 on a1((a+b*2), lower(t), (t||'x') desc nulls last, (a::text), (coalesce(a,b)), (case when a>1 then b else a end)) where a > 1 and b+1 < 4 or t is not null;
create unique index i3 on a1((abs(a)), (a = b), (t is null), (not (a=1)), (d + 1), (c || 'y'), (c = 'z'));
create index i4 on a1((-a), (extract(year from d)), (t collate "C"), (a::numeric(9,2)), (t collate "C"), (array[a,b]), greatest(a,b), nullif(a,b), (((a))));
create index i5 on a1(a) where (a > 1);
create index i6 on a1(a) where t is not null;
create index i7 on a1(a) where not (a>1 and b>1);
create statistics s1 on (a+1), b, (lower(t)) from a1;
create statistics s2 on (a+b*2) from a1;create statistics s3 on (case when a>1 then b else 3 end), a, (a::text) from a1;
create table a2(a int, b int, t text) partition by range ((a+1), b, lower(t), (a*2+b));
create table a21 partition of a2 for values from (1,2,'a',3) to (5,6,'b',7);
create view v1 as select a+b*2 as x, a = 1 and (b > 2 or a < 3) as y, not a=1 as z, (a+b)*2 w, a-(b-1) u, case when a+1>2 then b+1 end cc, a::text||'x' tt from a1 where a+1 > b and (b < 3 or t is null) order by a+1;
create function trf() returns trigger language plpgsql as 'begin return new; end';
create trigger tr before update on a1 for each row when (old.a+1 > new.b*2 and new.t is not null) execute function trf();
create policy po on a1 using (a+1 > b*2) with check (a > 1 and b < 2);
\d a1
\d a2
\d a21
\d+ v1
select relname, pg_get_indexdef(oid) from pg_class where relkind in ('i','I') and relname like 'i_' order by 1;
select relname, pg_get_indexdef(oid,0,true) from pg_class where relkind in ('i','I') and relname like 'i_' order by 1;
select relname, pg_get_indexdef(oid,0,false) from pg_class where relname='i2';
select relname, n, pg_get_indexdef(oid,n,true), pg_get_indexdef(oid,n,false) from pg_class, generate_series(1,9) n where relname in ('i1','i2','i3','i4') order by 1,2;
select conname, pg_get_constraintdef(oid), pg_get_constraintdef(oid,true) from pg_constraint where conrelid='a1'::regclass order by 1;
select pg_get_partkeydef('a2'::regclass);
select stxname, pg_get_statisticsobjdef(oid), pg_get_statisticsobjdef_columns(oid), pg_get_statisticsobjdef_expressions(oid) from pg_statistic_ext order by 1;
select pg_get_expr(indpred,indrelid), pg_get_expr(indpred,indrelid,true), pg_get_expr(indexprs,indrelid), pg_get_expr(indexprs,indrelid,true) from pg_index where indrelid='a1'::regclass order by indexrelid;
select pg_get_expr(adbin,adrelid), pg_get_expr(adbin,adrelid,true) from pg_attrdef where adrelid='a1'::regclass order by adnum;
select pg_get_viewdef('v1'::regclass), pg_get_viewdef('v1'::regclass,true);
select pg_get_viewdef('v1'::regclass,20);
select pg_get_triggerdef(oid), pg_get_triggerdef(oid,true) from pg_trigger where tgname='tr';
select pg_get_expr(polqual,polrelid), pg_get_expr(polqual,polrelid,true), pg_get_expr(polwithcheck,polrelid,true) from pg_policy;
create table t1(a int, b bigint, c varchar(5), t text, d date, n numeric(9,2), arr int[], bp char(3), ts timestamptz, f float8);
create view w1 as select a from t1 where b = 1 and n > 2 and f < 1.5 and d > '2020-01-01' and c = 'x' and bp = 'ab';
create view w2 as select case a when 1 then 'x' when 2 then t else c end z, coalesce(c, 'n') y, a::bigint + b q, -a m, arr[1] el, arr[1:2] sl from t1;
create view w3 as select c, count(*), sum(a+1) s, max(lower(t)) from t1 group by c having count(*) > 1 order by lower(c) desc, 2;
create view w4 as select a from t1 where a in (1,2,3) and c in ('a','b') and t like 'a%' and t not like 'b' and a = any(arr) and a <> all(array[1,2]) and a between b and 5 and b in (1,a);
create view w5 as select distinct lower(t) l, a % 2 as r from t1 where not (a = 1 or b = 2) and (a is null) is not true and (t is distinct from c) and not (f is not distinct from 1) order by l;
create view w6 as select a from t1 order by a+1, lower(t), coalesce(a,1), a::text nulls first limit 5 offset 1;
create view w7 as select a+1 from t1 x where x.a > 1 group by a+1, lower(t);
create view w8 as select now() - ts x, extract(epoch from ts) e, current_date cd, date '2020-02-03' dd, interval '1 day' i1, true tt, null nn, 'lit' li, 1.50 nu, -5 ne, 12345678901 bi, b'101' bb, array[a,2] ar, array[]::int[] em, '{1,2}'::int[] ia from t1;
create view w9 as select t || c a1, a || t a2, f*a a3, n+1 a4, b+a a5, d+1 a6, substr(t,1,2) a8,  'a'::varchar(3) a11, a::varchar(3) a12, c::varchar(3) a13, c::varchar a14, n::numeric a15, (5)::numeric(4,1) a16, '5.5'::numeric(4,1) a17, bp::char(5) a18, cast('a' as char(3)) a19 from t1;
select relname, pg_get_viewdef(oid) from pg_class where relname like 'w_' and relkind='v' order by 1;
select relname, pg_get_viewdef(oid, true) from pg_class where relname like 'w_' and relkind='v' order by 1;
create domain dm as int check (value > 0 and value < 10) check (value in (1,2,3)) default 3+1;
create domain dt as varchar(5) check (value ~ '^a' or length(value) > 2);
select conname, pg_get_constraintdef(oid), pg_get_constraintdef(oid,true) from pg_constraint where contypid in ('dm'::regtype,'dt'::regtype) order by 1;
create table u(x dm, y dt default 'abc', z dm[] , check (x + 1 > 2 and y = 'abc' and x = 3));
create index ui on u((x+1), lower(y)) where y > 'a' and x is not null;
\d u
\d+ t1
create sequence t1_seq;
create table v(a bigint default 1, b numeric default 0, c numeric default -1.5, d varchar(4) default 'x', e char(3) default 'y', f timestamptz default now(), g date default '2020-01-01', h text default null, i int[] default '{1}', j bool default false, k float8 default 1.5, l smallint default 3, m interval default '1 day', n text default current_user, o bytea default '\x00', p json default '{}', q int default (1+2)*3, r text default 'a' || 'b', s bigint default nextval('t1_seq'), u uuid default gen_random_uuid());
\d v
select pg_get_expr(adbin,adrelid) from pg_attrdef where adrelid='v'::regclass order by adnum;
create function fd(a bigint default 1, b text default 'x', c int default 1+1) returns int language sql as 'select 1';
select pg_get_function_arguments('fd'::regproc);
\restart
select relname, pg_get_indexdef(oid) from pg_class where relkind in ('i','I') and relname like 'i_' order by 1;
select relname, pg_get_indexdef(oid,0,true) from pg_class where relkind in ('i','I') and relname like 'i_' order by 1;
select relname, pg_get_indexdef(oid,0,false) from pg_class where relname='i2';
select relname, n, pg_get_indexdef(oid,n,true), pg_get_indexdef(oid,n,false) from pg_class, generate_series(1,9) n where relname in ('i1','i2','i3','i4') order by 1,2;
select conname, pg_get_constraintdef(oid), pg_get_constraintdef(oid,true) from pg_constraint where conrelid='a1'::regclass order by 1;
select pg_get_partkeydef('a2'::regclass);
select stxname, pg_get_statisticsobjdef(oid), pg_get_statisticsobjdef_columns(oid), pg_get_statisticsobjdef_expressions(oid) from pg_statistic_ext order by 1;
select pg_get_expr(indpred,indrelid), pg_get_expr(indpred,indrelid,true), pg_get_expr(indexprs,indrelid), pg_get_expr(indexprs,indrelid,true) from pg_index where indrelid='a1'::regclass order by indexrelid;
select pg_get_expr(adbin,adrelid), pg_get_expr(adbin,adrelid,true) from pg_attrdef where adrelid='a1'::regclass order by adnum;
select pg_get_viewdef('v1'::regclass), pg_get_viewdef('v1'::regclass,true);
select pg_get_viewdef('v1'::regclass,20);
select pg_get_triggerdef(oid), pg_get_triggerdef(oid,true) from pg_trigger where tgname='tr';
select pg_get_expr(polqual,polrelid), pg_get_expr(polqual,polrelid,true), pg_get_expr(polwithcheck,polrelid,true) from pg_policy;
select relname, pg_get_viewdef(oid) from pg_class where relname like 'w_' and relkind='v' order by 1;
select relname, pg_get_viewdef(oid, true) from pg_class where relname like 'w_' and relkind='v' order by 1;
select conname, pg_get_constraintdef(oid), pg_get_constraintdef(oid,true) from pg_constraint where contypid in ('dm'::regtype,'dt'::regtype) order by 1;
select pg_get_expr(adbin,adrelid) from pg_attrdef where adrelid='v'::regclass order by adnum;
select pg_get_function_arguments('fd'::regproc);
\d a1
\d v
\d u
create domain cidr_in as cidr check (value in ('192.168.0.0/24','10.0.0.0/8')); create domain vc_in as varchar(5) constraint c2 check (value in ('a','b')); create domain bp as char(5) constraint c3 check (value in ('a','b')); create type mood as enum('sad','ok'); create table q(h mood check (h in ('sad','ok')), i mood check (i <> all ('{sad}')), j mood[] check (j in ('{sad}','{ok}')), a varchar(5) check (a in ('a','b')), b cidr check (b in ('10.0.0.0/8','11.0.0.0/8')), c int default case when true then 1 else 0 end, d varchar check (d = any (array['a','b'])), e varchar check (e not in ('x', 'y')), f varchar check (f in ('x'::text,'y')), g varchar check (g = any ('{a,b}')));
select conname, pg_get_constraintdef(oid) from pg_constraint where contype='c' and oid >= 16384 order by 1;
\restart
select conname, pg_get_constraintdef(oid) from pg_constraint where contype='c' and oid >= 16384 order by 1; select 'c'::vc_in; select 'a '::vc_in, 'b'::bp;
drop table q; drop type mood cascade; drop domain cidr_in, vc_in, bp;
