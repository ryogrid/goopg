-- SELECT and SELECT ALL may have an empty list, SELECT DISTINCT may not.
create table t (a int, b int);
insert into t values (1, 1), (1, 2), (2, 1);
select from t;
select all from t;
select all a from t;
select distinct from t;
select distinct from t where a > 0;
select distinct;
select distinct on (a) from t;
select distinct a from t order by a;
select distinct on (a) a, b from t order by a, b desc;
