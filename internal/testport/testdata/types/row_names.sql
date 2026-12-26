-- the rows of a view keep the names of its columns
create table tv(a int, b text); insert into tv values(1,'x'); create view v31(p,q) as select a,b from tv; create view v32(p,q) as select distinct a,b from tv; select to_jsonb(z) from v31 z(m); select to_jsonb(z) from v32 z(m); create view v30(x,y) as select 1 as a, 'b'::text as b; select to_jsonb(z) from v30 z(m); select to_jsonb(z) from tv, v30 z(m)
drop view v31, v32, v30;
create view v30(x,y) as select 1 as a, 'b'::text as b;
select to_jsonb(q) from tv q(m,n); select row_to_json(q) from tv q(m); select to_jsonb(q) from v30 q(m); select row_to_json(q) from (select 1 as a, 2 as b) q(c); with q(k,l) as (select * from tv) select to_jsonb(q) from q; with q(k,l) as (select * from tv) select to_jsonb(z) from q z(u); select to_jsonb(q) from generate_series(1,1) q(m); select pg_typeof(q) from v30 q(m,n); select to_jsonb(q) from (values(1,2)) q(m,n); select to_jsonb(s) from (select q from v30 q(m,n)) s; select to_jsonb(v30) from v30; select jsonb_agg(q), array_agg(q) from v30 q(m,n); select to_jsonb(j) from (tv q(m,n) join v30 on true) j(a1,a2,a3);
create function length(x tv) returns int language sql as 'select 99'; select length(tv) from tv; select length(tv), length(tv)+1, length(t.*) from tv, tv t; select t.length from tv t;create function l2(x tv) returns int language sql as 'select $1.a'; select l2(tv) from tv; create table tt as select length(tv), l2(tv) from tv; \d tt
create view vv as select length(tv), l2(tv) from tv; \d vv
create function abs(x tv) returns int language sql as 'select 98'; select abs(tv) from tv;
