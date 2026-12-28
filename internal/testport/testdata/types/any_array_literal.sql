-- An array literal beside ANY and ALL in EXPLAIN.
create type e as enum ('a','b'); create table t (n name, d text, c char(3), x "char", en e, by bytea, dd date, bo bool, iv interval, i int);
explain (costs off) select * from t where n = any ('{a,b}'::name[]);
explain (costs off) select * from t where n = any ('{a,b}');
explain (costs off) select * from t where n <> all ('{a,b}'::name[]);
explain (costs off) select * from t where n = any (array['a','b']::name[]);
explain (costs off) select * from t where n = any ('{a,b}'::text[]);
explain (costs off) select * from t where d = any ('{a,b}'::name[]);
explain (costs off) select * from t where c = any ('{a,b}'::char(3)[]);
explain (costs off) select * from t where c = any ('{a,b}'::char(5)[]);
explain (costs off) select * from t where x = any ('{a,b}'::"char"[]);
explain (costs off) select * from t where en = any ('{a,b}'::e[]);
explain (costs off) select * from t where by = any ('{a,b}'::bytea[]);
explain (costs off) select * from t where dd = any ('{2020-01-01}'::date[]);
explain (costs off) select * from t where bo = any ('{t}'::bool[]);
explain (costs off) select * from t where iv = any ('{1 day}'::interval[]);
explain (costs off) select * from t where n = 'a' and i = any ('{1,2}') and d = any ('{a,NULL}') and c = any ('{a,b}');
