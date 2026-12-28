-- Ranges and multiranges in rows, indexes and statistics.
set timezone='UTC';
create type mood as enum ('sad','ok','happy');
create type er as range (subtype=mood);
create type fr as range (subtype=float8, subtype_diff=float8mi);
create type tr as range (subtype=text, collation="C");
create type co as (a int, b text);
create type cor as range (subtype=co);
create domain dfl as float8;
create domain di as int4range check (not isempty(value));
create table r (id int primary key, i4 int4range, i8 int8range, n numrange, d daterange, ts tsrange, tz tstzrange, e er, f fr, t tr, c cor, x di,
 mi int4multirange, mn nummultirange, mt tstzmultirange, me er_multirange, mc cor_multirange, ai int4range[], ats tsrange[], am int4multirange[], ae er[]);
insert into r values
(1,'[1,5)','[1,5]','[1.50,2.5]','[2020-01-01,2020-02-01]','[2020-01-01 10:00,2020-01-02)','(2020-01-01 10:00+02,)','[sad,happy)','[1.5,2)','[a,"b c"]','["(1,x)","(2,y)"]','[1,3]',
 '{[1,3),[5,8),[10,12),[20,22),[30,32),[40,42)}','{[1.5,2],(3,)}','{[2020-01-01,2020-01-02),[2021-01-01,)}','{[sad,ok),[happy,happy]}','{["(1,x)","(2,y)"]}',array['[1,2]'::int4range,null,'empty','(,)'],array['[2020-01-01,2021-01-01)'::tsrange],array['{[1,2),[3,4)}'::int4multirange,'{}'],array['[sad,ok]'::er]),
(2,'empty','empty','empty','empty','empty','empty','empty','empty','empty','empty',null,'{}','{}','{}','{}','{}','{}','{}','{}','{}'),
(3,'(,)','(,)','(,)','(,)','(,)','(,)','(,)','(,)','(,)','(,)','(,)','{(,)}','{(,)}','{(,)}','{(,)}','{(,)}','{}','{}','{}','{}'),
(4,'[3,)','(,7]','(,2.5)','[infinity,]','(-infinity,infinity)','[,2020-01-01]','[ok,]','[,1e300)','["",z)','("(,)",)','[5,6]','{(,3),[7,)}','{(,1],[2.0,2.0]}',null,null,null,'{NULL}',null,null,null),
(5,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null);
select * from r order by id;
\d r
select id, pg_column_size(i4), pg_column_size(i8), pg_column_size(n), pg_column_size(d), pg_column_size(ts), pg_column_size(e), pg_column_size(f), pg_column_size(t), pg_column_size(c), pg_column_size(x), pg_column_size(mi), pg_column_size(mn), pg_column_size(mt), pg_column_size(me), pg_column_size(mc), pg_column_size(ai), pg_column_size(ats), pg_column_size(am), pg_column_size(ae) from r order by id;
select pg_column_size('[1,5)'::int4range), pg_column_size('{[1,5),[7,9)}'::int8multirange) from r where id=1;
alter type mood rename value 'sad' to 'bad';
select id, e, me, ae from r order by id;
select id from r where e = '[bad,happy)';
select e, count(*) from r group by e order by e;
create index on r(i4); create index on r(n); create index on r(e); create index on r(t); create index on r(mi); create index on r(ai); create index on r(ts, id); create index on r(c); create index rh on r using hash(i8);
analyze r;
set enable_seqscan=off;
select id,i4 from r order by i4; select id,n from r order by n desc; select id,e from r order by e; select id,t from r order by t; select id,mi from r order by mi; select id,ai from r order by ai, id; select id,ts from r order by ts; select id,c from r order by c;
select id from r where i4='[1,4]'; select id from r where i4 < '[3,)' order by 1; select id from r where n >= '[1.5,2.5]' order by 1; select id from r where i8='[1,6)'; select id from r where mi='{(,3),[7,)}'; select id from r where c > 'empty' order by 1; select id from r where ts is null;
explain (costs off) select id from r where i4='[1,4]';
explain (costs off) select i4 from r order by i4;
explain (costs off) select id from r where i8='[1,6)';
reset enable_seqscan;
select lower(i4), upper(n), isempty(d), lower_inc(ts), upper_inf(tz), i4 && '[2,3)', n @> 2.0, i4 * '[2,9)', i4 + '[5,6)', lower(e), lower(t), lower(c), lower(mi), range_merge(mi) from r where id=1;
select unnest(mi) from r where id=1;
select range_agg(i4) from r where id<>5; select range_intersect_agg(i4) from r where id in (1,3);
update r set i4 = i4 * '[2,100)', e = '[ok,ok]' where id=1 returning i4,e;
update r set i8 = i4::text::int8range where id=1 returning i8;
select attname, null_frac, avg_width, n_distinct, most_common_vals, histogram_bounds, correlation from pg_stats where tablename='r' order by attname;
select attname, attlen, attbyval, attalign, attstorage, atttypid::regtype from pg_attribute where attrelid='r'::regclass and attnum>0 order by attnum;
create table r2 as select * from r; select * from r2 except select * from r; select count(*) from r2 join r using (i4,n,e,t,c,mi);
create unique index on r2(i4); insert into r2(i4) values ('[2,4]');
insert into r2(i4) values ('[2,4]') on conflict (i4) do update set id=77 returning id;
alter table r2 alter i4 type int8range using i4::text::int8range, alter n type text; select id,i4,n from r2 order by id;
alter table r2 add z int4range default '[1,2]', add zz er default '[bad,ok]'; select z,zz from r2 limit 1;
alter table r2 alter i8 type int4range;
create table p (k int4range, v int) partition by list (k); create table p1 partition of p for values in ('[1,2)','empty'); create table p2 partition of p default;
insert into p values ('[1,1]',1),('empty',2),('[5,6)',3); select tableoid::regclass,* from p order by v; explain (costs off) select * from p where k='[1,2)';
create table h (k numrange) partition by hash (k); create table h0 partition of h for values with (modulus 2, remainder 0); create table h1 partition of h for values with (modulus 2, remainder 1);
insert into h select numrange(g,g+1) from generate_series(1,20) g; select tableoid::regclass, count(*) from h group by 1 order by 1;
create table rr (r int4range, m int4multirange, ex er); insert into rr select int4range(g%50, g%50+g%7+1), int4multirange(int4range(g,g+1),int4range(g+3,g+9)) from generate_series(1,2000) g;
select r, count(*) from rr group by r order by count(*) desc, r limit 5; select count(distinct m) from rr; select min(r), max(r), min(m), max(m) from rr;
select r from rr order by r limit 3; select count(*) from rr a join rr b on a.r=b.r;
create table comp (v co, w r); 
create type hasr as (a int4range, b er, c numrange[]); create table hr (h hasr, g hasr[]); insert into hr values (row('[1,2]','[bad,ok]',array['[1,2]'::numrange]), array[row('empty',null,null)::hasr]); select *, (h).a from hr; alter type mood rename value 'ok' to 'fine'; select * from hr;
select r from r where i4 = 'x'; insert into r(id,i4) values (9,'[5,1]'); insert into r(id,e) values (9,'[bad,nope]');
do $$ declare v int4range; m er; begin select i4,e into v,m from r where id=1; raise notice '% % %', v, lower(v), m; end $$;
copy r(id,i4,e,mi,ai) to stdout;
select row_to_json(r) from (select id,i4,mi,ai from r where id<3) r;
