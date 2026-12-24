-- records: input, casts, comparison, null tests
\set VERBOSITY verbose
create type c1 as (a int, b text); create type c2 as (x c1, y numeric(4,1)); create type cv as (v varchar(3), d date); create domain dp as int check (value > 0); create type cd as (p dp, q dp);
create table tt (a int, b text); create table ee ();
select '(1,x)'::c1; select ' ( 1 , x ) '::c1; select '(1,)'::c1; select '(,)'::c1; select '(,"")'::c1; select '(1,"a""b\\c\"d")'::c1; select '(1,a b)'::c1;
select '1,x'::c1; select '(1)'::c1; select '(1,2,3)'::c1; select '(1,x'::c1; select '(1,x)y'::c1; select '(1,"x)'::c1; select '(x,1)'::c1; select ''::c1; select '(1,x\'::c1;
select '("(1,x)",2.55)'::c2; select '("(1,x,3)",2.55)'::c2; select '("(1,x)",12345)'::c2;
select '(abcd,2020-01-01)'::cv; select '(abc,2020-13-01)'::cv; select '(0,1)'::cd; select '(1,1)'::cd; select '(1,)'::cd;
select '(1,2)'::record; select row(1,2)::c1; select row(1,'a')::tt; select row(1)::c1; select row(1,2,3)::c1; select row('x','y')::c1; select row(1,date '2020-01-01')::c1;
select '()'::ee; select '(1)'::ee; select row()::ee; select row();
select pg_input_is_valid('(1,x,3)', 'c1'), pg_input_is_valid('(1,x)', 'c1'); select * from pg_input_error_info('(1,x,3)', 'c1'); select * from pg_input_error_info('(x,1)', 'c1');
select row(1,2) = row(1,2), row(1,null) = row(1,null), row(1,2) < row(1,3), row(1,null) < row(1,2);
select a, b, a = b eq, a < b lt, a <> b ne, a >= b ge from (values ('(1,a)'::c1, '(1,a)'::c1), ('(1,)', '(1,)'), ('(1,)', '(1,a)'), ('(,a)', '(2,a)'), ('(1,b)', '(1,a)')) v(a,b);
select '(1,a)'::c1 = '(1,a)'::tt; select '(1,a)'::c1 = '("(1,a)",1)'::c2; select '(1,a)'::c1::record = '("(1,a)",1)'::c2::record; select row(1,2)::record = row(1,'a'::text)::record; select row(1,2)::record < row(1,2,3)::record; select row(1,2)::record = row(1,2,3)::record;
select row(1, point '(1,1)')::record = row(1, point '(1,1)')::record; select row(1, json '1')::record < row(1, json '1')::record; 
select record_eq(row(1,2), row(1,2)), record_ne(row(1,2), row(1,3)), record_lt(row(1), row(2)), btrecordcmp(row(1,2), row(1,3))::int, record_image_eq(row(1.0), row(1.00)), row(1.0)::record *= row(1.00)::record, row(1.0) = row(1.00);
select row(1,2)::record is distinct from row(1,2)::record, row(null,null)::record is null, '(,)'::c1 is null, '(,)'::c1 is not null, '(1,)'::c1 is null, '(1,)'::c1 is not null;
insert into tt values (2,'b'), (1,'z'), (1,null), (null,'q'), (1,'a'); select tt from tt order by tt; select distinct tt from tt order by tt desc; select max(tt) from tt; select tt from tt where tt = '(1,a)'; select tt, count(*) from tt group by tt order by 1;
select t1 from tt t1 join tt t2 on t1 = t2 order by 1; select t1 from tt t1 where t1 in (select t2 from tt t2) order by 1; select tt from tt where tt = any (array['(1,a)','(2,b)']::tt[]) order by 1;
select array_agg(tt order by tt) from tt; select '{"(1,a)","(2,b)"}'::c1[]; select '{"(1,a)","(2)"}'::c1[]; select hash_record('(1,a)'::c1) = hash_record('(1,a)'::tt), hash_record(row(1, json '1'));
create table ci (c c1); create unique index on ci (c); insert into ci values ('(1,a)'), (row(1,'b')); insert into ci values ('(1,a)'); insert into ci values ('(1,a,b)'); select * from ci order by c; select (c).a, (c).b from ci where c > '(1,a)'; explain (costs off) select * from ci where c = '(1,a)';
create table cj (j c1, k json); create index on cj (j); select (row(1,2)).f1; select (c).nosuch from ci; select (row(1,2)::c1).*;
copy tt from stdin;
1	(1,
\.
copy ci from stdin;
(1,2,3)
\.
 select tt::text, tt::text::tt from tt where a = 2;  select tt.*::text from tt limit 0;
alter table tt add column n int default 7; select tt from tt where a = 2; select '(2,b)'::tt; alter table tt drop column b; select tt from tt where a = 2; select '(2,3)'::tt; select row(2,3)::tt;
select '(1,a)'::c1 = '("(1,a)",1)'::c2;
select '(1,a)'::c1::record = '("(1,a)",1)'::c2::record;
select '(,)'::c1 is null, '(,)'::c1 is not null, '(1,)'::c1 is null, '(1,)'::c1 is not null;
explain (costs off, verbose) select '(,)'::c1 is null from generate_series(1,1);
select row(row(null)) is null, row(row(null)) is not null, x is null, x is not null from (select row(null,null) x) y;
 create table tx (c c1, d c2); insert into tx values ('(1,10)','("(1,a)",1)');
explain (costs off, verbose) select '(1,a)'::c1 is null, '(1,a)'::c1, c = d, c = '(1,a)'::c1, c is null, '(1,10)'::c1 < '(1,9)'::c1 from tx;
select c = d from tx; 
select c < '(1,9)'::c1, '(1,10)'::c1 < '(1,9)'::c1 from tx;
create table rn (k int, r c2, n numeric); insert into rn values (1, '("(1,10)",1.0)', 1.0), (2, '("(1,9)",1)', 1.00), (3, '("(1,10)",1)', 1), (4, '(,1)', null), (5, '(,1.0)', null);
select k from rn order by r, k; select a.k, b.k from rn a join rn b on a.r = b.r order by 1, 2; select x.k, y.k from (select k, n from rn) x join (select k, n from rn) y on row(x.n) = row(y.n) order by 1, 2;
select a.k, b.k from (select n from rn) x(k) right join rn a on true join rn b on row(a.n, a.r) = row(b.n, b.r) where false; select count(*) from rn a, rn b where a = b; select count(*) from rn a where a in (select b from rn b); select count(*) from rn a where a not in (select b from rn b where k > 1);
select max(r), min(r) from rn; select a.k from rn a where row(a.n, 1) = row(a.n, 1) order by 1; select a.k from rn a where row(a.*) = a order by 1; select a.k from rn a where a.r = any (array['("(1,9)",1.00)', '(,1.00)']::c2[]) order by 1;
select k, r is null, r is not null, (r).x is null from rn order by k; select row(row(null)) is null, x is null, x is not null from (select row(null, null) x) y;
select k, lag(r) over (order by r, k) from rn order by k; select row(1, 2)::record between row(1, 1)::record and row(1, 3)::record; select case when r = '("(1,9)",1)'::c2 then 'y' end from rn order by k;
create domain dc as c1 check ((value).a > 0); select '(1,a)'::dc; select '(0,a)'::dc; select row(1,'a')::dc = row(1,'a')::c1; prepare pr(c1) as select $1 = '(1,a)'::c1, $1 is null; execute pr('(1,a)'); execute pr('(,)');
create function fr(c1) returns boolean language plpgsql as 'declare x c1 := $1; begin return x = $1 and x is not null; end'; select fr('(1,a)'), fr('(1,)'), fr('(,)');
select row(5,1) = any(array[row(5,1), row(1,2)]), row(5,1) = any(array[row(1,2)] || row(5,1)), array[row(5,1)] || row('a b',2);
with recursive g(f,t,p,c) as (values(1,2,array[row(1,2)],false) union all select t, f, p || row(t,f), row(t,f) = any(p) from g where not c) select * from g;
