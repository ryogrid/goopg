-- Input and output of the reg* types: the value is an OID, the name is looked up
-- when it is read and when it is written.
\set SHOW_CONTEXT never
create table t(a int); create schema s; create table s.u(a int);
create collation s.co from "C"; create text search configuration s.tc (copy = english); create role reg_input_r;
select '{t,s.u,pg_class}'::regclass[];
select '{t,nope}'::regclass[];
select 'nope'::regclass;
select x from (values ('{nope}')) v(x) where x::regclass[] is null;
select 'english'::regconfig, 'simple'::regdictionary, 's.tc'::regconfig;
select 'nope'::regconfig;
select 'nope'::regdictionary;
select 's.nope'::regconfig;
select 'x.nope'::regconfig;
select 'a.b.c.d'::regconfig;
select 'C'::regcollation, '"C"'::regcollation, 's.co'::regcollation;
select 'nope'::regcollation;
select 'nope'::regnamespace;
select 'nope'::regrole;
select 'nope'::regproc;
select 'nope'::regoper;
select 'nope'::regtype;
select 'nope(int)'::regprocedure;
select 'nope(int,int)'::regoperator;
select 1259::regclass, 1259::oid::regclass, 'pg_class'::regclass::oid, 'pg_class'::regclass::int, 'pg_class'::regclass::int8;
select 65::regproc, 96::regoper, 96::regoperator, 23::regtype, 65::regprocedure, 10::regrole, 11::regnamespace, 100::regcollation, 3748::regconfig, 3765::regdictionary;
select 65::regproc::oid, 96::regoper::oid, 23::regtype::oid, 65::regprocedure::oid, 11::regnamespace::oid, 100::regcollation::oid, 3748::regconfig::oid, 3765::regdictionary::oid;
select '-'::regclass, '0'::regclass, 0::regclass, '-'::regconfig, '0'::regcollation, 99999::regclass, 99999::regtype, 99999::regproc, 99999::regconfig;
select 'pg_class'::regclass = 1259, 'pg_class'::regclass = 1259::oid, 1259 = any('{pg_class}'::regclass[]), 'pg_class'::regclass = any('{1259,1247}'), 'int4'::regtype = 23, 'int4in'::regproc = 42, '=(int4,int4)'::regoperator = 96;
select oid::regclass, relnamespace::regnamespace, relowner::regrole from pg_class where relname in ('pg_class','t') order by 1;
create table r(a regclass, b regtype[], c regproc, d regconfig, e regcollation, f regrole);
insert into r values ('t','{int4,text}','int4in','english','"C"','reg_input_r'), (null,null,null,null,null,null),('nope','{}',null,null,null,null);
insert into r values ('t','{int4,text}','int4in','english','"C"','reg_input_r');
insert into r values ('t','{int4,nope}','int4in','english','"C"','reg_input_r');
insert into r values ('t','{int4}','int4in','nope','"C"','reg_input_r');
select * from r; select a::oid = 't'::regclass, b[1]::oid, c::oid, d::oid, e::oid from r;
select pg_typeof('t'::regclass::text), 't'::regclass::text || 'x', 't'::text::regclass;
select pg_input_is_valid('nope','regclass'), (pg_input_error_info('nope','regconfig')).*;
select to_regclass('nope'), to_regtype('int4'), to_regproc('int4in'), to_regcollation('"C"');
create table q(a regnamespace, b regoper, c regoperator, d regconfig, e regdictionary, f regnamespace[], g regconfig[]);
insert into q values ('pg_catalog','pg_catalog.||/','+(int4,int4)','english','simple','{public}','{english,simple}');
insert into q values ('public','||/','+(int4,int4)','english','simple','{public}','{english,simple}'),(null,null,null,null,null,null,null),('-','0','0','-','-','{-}','{-}');
insert into q(a,d) select 11::regnamespace, 'german';
select * from q; select a::oid, b::oid, c::oid, d::oid, e::oid, f::oid[], g[1]::oid, a::text, d::text, d||'x' from q; create index on q(a); create index on q(c); set enable_seqscan=off; select a from q where a = 'pg_catalog'::regnamespace;
select a from q order by a; select c from q where c='+(int4,int4)'::regoperator;
select a, count(*) from q group by a order by a; select d, count(*) from q group by d order by d; select d from q where d = 'german'::regconfig; select d from q where d::oid = 'german'::regconfig;
copy q to stdout; copy q(a,b,c,d,e) from stdin;
pg_catalog	pg_catalog.||/	+(int4,int4)	english	simple
\.
create text search configuration tc (copy=english); create schema s2; create text search configuration s2.tc2 (copy=english); create text search dictionary s2.td (template=simple);
select 'tc'::regconfig, 's2.tc2'::regconfig, 's2.td'::regdictionary, 's2.tc2'::regconfig::oid >= 16384; set search_path = s2; select 'tc2'::regconfig, 'td'::regdictionary, 'public.tc'::regconfig; 
prepare x(regclass) as select $1, $1::oid, $1::text; execute x('pg_class'); execute x(1259);
select format('%s %I', 'pg_class'::regclass, 'pg_type'::regclass), 'pg_class'::regclass || 'a', concat(1259::regclass, 11::regnamespace), array_agg(x) from (values (1259::regclass),(0)) v(x);
select '' ::regclass; select ' pg_class '::regclass; select (-1)::int4::oid::regclass; select 5000000000::regclass; select '5000000000'::regclass;
select '25 1082'::oidvector::regtype[], array[23,25]::oid[]::regtype[], proargtypes::regtype[], proallargtypes::regtype[] from pg_proc where oid=1299 or oid = 2;
select x::regtype from unnest(array['int4','text[]']) x; select '{int4,"character varying"}'::regtype[]; select array['int4','text']::regtype[];
select case when 65::regproc::text = '-' then 1 end, 0::regproc::text, coalesce(null, 0::regproc), 65::regproc <> 0, 0::regproc is null, oprcode, oprcode::oid, oprcode = 65 , oprcode::regprocedure from pg_operator where oid = 96;
select min(x::oid), max(x) from (values (65::regproc)) v(x); select 65::regproc::varchar(3), 65::regproc::name; select cast('int4in' as regproc) , regproc 'int4in', regclass('pg_class'), regconfig('english');
-- operators show their schema when the search path does not lead to them
reset search_path;
create operator ~=~ (function = int4eq, leftarg = int4, rightarg = int4);
select '~=~(int4,int4)'::regoperator, '~=~(int4,int4)'::regoperator::text; set search_path = '';
select 'public.~=~(int4,int4)'::regoperator, 'public.~=~(int4,int4)'::regoperator::text, 'public.t'::regclass; reset search_path;
-- the position of a literal that an assignment reads; the length coercion and values of rows have none
create table i(a int, d date, v varchar(2), n numeric(3,1), b bit(2), e float8[]);
insert into i values (1, null, 'a'), ('1x', null, 'b');
insert into i(d) select '2020-13-01';
insert into i(v) values ('abc');
insert into i(n) values ('100');
insert into i(b) values ('101');
insert into i(a) select x::int from (values ('1x')) v(x);
insert into i values (1);
update i set a = 2, d = 'x';
insert into i(a) values ('3x') on conflict do nothing;
select '-1'::oid, (-1)::int4::oid, 4294967295::oid::int4;
select '4294967296'::oid;
drop owned by reg_input_r; drop role reg_input_r;
