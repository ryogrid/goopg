-- See TestPort_SelectItems.
create temp table t(x int, y text); insert into t values (1,'a'),(2,'b'),(3,null);
select * from (select zz from t) s(a);
select * from (select zz from t) s;
select * from (select x from zz) s(a);
select * from (select x from t where q.x=1) s(a);
select * from t, lateral (select zz) s(a);
select * from t, lateral (select t.x+1) s(a);
select * from (select t.x from t) s(a), lateral (select s.a) q(b);
select (select a from (select t.x) s(a)) from t;
select * from t a, lateral (select * from t b, lateral (select a.x+b.x) s(c)) d(e,f,g);
select c.relname from pg_class c cross join lateral (select c.relkind in ('p','I')) as p(inherited) where c.relname='pg_class' and not p.inherited;
