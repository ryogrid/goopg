-- P18-166: an array || a NULL element, whatever expression gives it
create table t(i int, a int[], tx text, x text[]); insert into t values (null, '{1}', null, '{a}'), (2, null, 'b', null);
select '{1,2}'::int[] || (~ i), '{1,2}'::int[] || i, i || '{1,2}'::int[], (i + 1) || a, a || (i + 1), a || array_position('{1}'::int[], i), array_append('{1}'::int[], ~ i), tx || x, x || tx, x || lower(tx), lower(tx) || x, a || a, a || '{1}'::int[] || i, (~ i) || '{1,2}'::int[], array_position('{1,2}'::int[], i) || '{1,2}'::int[] from t;
