-- The types of the results of aggregates.
CREATE TABLE t (i2 int2, i4 int4, i8 int8, n numeric(8,2), f4 float4, f8 float8, b bool, bt bit(4), s varchar(5), a int[], d date);
INSERT INTO t VALUES (1, 6, 12, 1.5, 1.5, 2.5, true, '0110', 'ab', '{1,2}', '2020-01-02'), (3, 5, 10, 2.25, 2.5, 4.5, false, '0011', 'cd', '{3}', '2020-01-01'), (NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL);
SELECT bool_and(b), bool_or(b), every(b), bool_or(i4 = 5) FROM t \gdesc
SELECT bool_and(b), bool_or(b), every(b), bool_or(i4 = 5) FROM t;
SELECT bit_and(i2), bit_or(i4), bit_xor(i8) FROM t \gdesc
SELECT bit_and(i2), bit_or(i4), bit_xor(i8), bit_and(bt), bit_or(bt), bit_xor(bt) FROM t;
SELECT any_value(i4) AS i, any_value(n) AS n, any_value(s) AS s, any_value(a) AS a, any_value(d) AS d, any_value(b) AS b FROM t WHERE i4 = 6 \gdesc
SELECT any_value(i4) AS i, any_value(n) AS n, any_value(s) AS s, any_value(a) AS a, any_value(d) AS d, any_value(b) AS b FROM t WHERE i4 = 6;
SELECT variance(i4) AS a, var_pop(n) AS b, var_samp(f4) AS c, stddev(f8) AS d, stddev_pop(i2) AS e, stddev_samp(f8) AS f FROM t \gdesc
SELECT variance(i4) AS a, var_pop(n) AS b, var_samp(f4) AS c, round(stddev(f8)::numeric, 9) AS d, stddev_pop(i2) AS e FROM t;
CREATE TABLE r AS SELECT i4 % 2 AS k, bool_or(b) AS b, bit_or(i2) AS i, any_value(a) AS a, stddev_pop(f8) AS f FROM t WHERE i4 > 0 GROUP BY 1;
\d r
SELECT * FROM r ORDER BY k;
SELECT k FROM r WHERE b ORDER BY k;
SELECT CASE WHEN bool_or(b) THEN 'yes' ELSE 'no' END, NOT every(b) AS n FROM t;
SELECT i4 FROM t GROUP BY i4 HAVING bool_or(b) ORDER BY i4;
SELECT bit_or(i4) & 3 AS x FROM t WHERE i4 = 6;
SELECT bool_or(b) FROM t WHERE false;
DROP TABLE t, r;
