create schema s2; create type r as range(subtype=int4); create type s2.rx as range(subtype=text, multirange_type_name=mm);
create type s2.q as range(subtype=int4, multirange_type_name=s2.qm); create type q2 as range(subtype=int4, multirange_type_name=s2.q2m);
select castsource::regtype, casttarget::regtype, castfunc::regprocedure, castcontext, castmethod from pg_cast where oid >= 16384 order by oid;
\dC r
select typname, typnamespace::regnamespace from pg_type where typname ~ '^_?(r|mm|q|qm|q2|q2m|r_mult.*)$' and oid >= 16384 order by typname collate "C";
select proname, pronamespace::regnamespace, proargtypes::regtype[], provariadic::regtype from pg_proc where oid >= 16384 order by oid;
\df r_multirange
drop cast (r as r_multirange); drop cast (r as r_multirange) cascade; create cast (r as r_multirange) with inout;
create view v as select '[1,3)'::r::r_multirange as m;
select '[1,3)'::r::r_multirange, cast('[1,3)'::r as r_multirange), r_multirange('[1,3)'::r, '[7,8)'), r_multirange(variadic array['[1,3)'::r]), r_multirange(), '[a,b)'::s2.rx::mm;
alter type r set schema s2; alter type mm set schema public; 
select typname, typnamespace::regnamespace from pg_type where typname ~ '^_?(r|mm|r_mult.*)$' and oid >= 16384 order by typname collate "C";
create schema s3; alter type s2.rx set schema s3; alter type s2.r rename to rr; alter type s2.rr set schema s3; alter type r_multirange set schema s3; alter type s3.r_multirange rename to rmu;
select typname, typnamespace::regnamespace from pg_type where typname ~ '^_?(r|rr|rmu|mm|r_mult.*)$' and oid >= 16384 order by typname collate "C";
select proname, pronamespace::regnamespace, proargtypes::regtype[], provariadic::regtype, prorettype::regtype from pg_proc where oid >= 16384 order by oid;
create table t(a s3.rr, b s3.rmu, c s3.rr[], d s3.rmu[], e mm); insert into t values ('[1,3)', '{[1,3)}', '{"[1,3)"}', '{"{[1,3)}"}', '{[a,b)}'); \d t
select a::s3.rmu, a <@ b, range_agg(a) from t group by a, b; select pg_typeof(range_agg(a)), pg_typeof(e) from t group by e;
\d+ v
drop type s3.rmu; drop type s3.rmu cascade; drop type s3.rr; drop schema s3;
alter type s3.rmu set schema nosch; create type mm as (a int); alter type s2.q set schema s3; alter type s2.qm set schema public;
comment on cast (s3.rr as s3.rmu) is 'x'; select obj_description(oid, 'pg_cast') from pg_cast where castsource = 's3.rr'::regtype;
drop table t; drop view v; drop type s3.rr cascade; select count(*) from pg_cast where oid >= 16384; drop type q2; select count(*) from pg_cast where oid >= 16384; select count(*) from pg_proc where oid >= 16384 and proname <> 'r';
drop schema s2, s3 cascade; select count(*) from pg_type where typtype in ('m','r') and oid >= 16384;
create temp table tt(a int); create type pg_temp.tr as range(subtype=int4); select castsource::regtype, casttarget::regtype from pg_cast where oid >= 16384; select '[1,2)'::pg_temp.tr::pg_temp.tr_multirange;
create type z as range(subtype=int4, multirange_type_name=nosch.zm); create type z as range(subtype=int4, multirange_type_name=r); alter type tr_multirange owner to postgres;
create schema k; create type k.za as range(subtype=float8, multirange_type_name=zm); create table kt(a k.za, b zm); insert into kt values ('[1,2)','{[3,4)}'); select a::zm, b from kt; alter type zm owner to postgres; alter type zm set schema k; select a::k.zm, b, pg_typeof(b), k.zm(a) from kt;
select classid::regclass, refclassid::regclass, deptype, count(*) from pg_depend where objid in (select oid from pg_cast where castsource='k.za'::regtype) group by 1,2,3 order by 1,2,3;
create type k.rg as range(subtype=int4); create table u(r k.rg, m k.rg_multirange, n int); insert into u values ('[1,3)', '{[1,3)}', 1);
select r::k.rg_multirange = m, m @> r, count(*) from u group by 1,2;
create function f(k.rg_multirange) returns int language sql as 'select 1'; select f(r) from u; select f(r::k.rg_multirange) from u; select f(k.rg_multirange(r)) from u;
insert into u(r, m) select '[5,6)'::k.rg, '[5,6)'::k.rg; insert into u(r, m) select '[5,6)'::k.rg, '[5,6)'::k.rg::k.rg_multirange; table u;
do $$ declare m k.rg_multirange; r k.rg := '[1,4)'; begin m := r; raise notice '%', m; end $$;
\dC k.*
do $$ declare m int4multirange; r int4range := '[1,4)'; begin m := r; raise notice '%', m; end $$;
