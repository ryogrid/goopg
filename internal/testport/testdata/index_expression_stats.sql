-- Statistics of index expressions: the rows that a plan expects, and pg_stats.
CREATE FUNCTION expects(q text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE line text;
BEGIN
  FOR line IN EXECUTE 'EXPLAIN ' || q LOOP
    RETURN substring(line FROM 'rows=[0-9]+');
  END LOOP;
END $$;
CREATE TABLE ei (a int, b int, t varchar(20), d date, n numeric);
INSERT INTO ei SELECT i, i % 100, 'Name' || i % 500, date '2020-01-01' + i % 300, CASE WHEN i % 4 > 0 THEN i % 40 END FROM generate_series(1, 20000) i;
CREATE INDEX ei_a2 ON ei ((a * 2));
CREATE INDEX ei_low ON ei (lower(t));
CREATE INDEX ei_ba ON ei (b, (b % 10), (n + 1));
CREATE INDEX ei_part ON ei (abs(a - 1000)) WHERE b < 50;
CREATE UNIQUE INDEX ei_up ON ei ((a::text || 'x'));
CREATE INDEX ei_bool ON ei ((b % 10 = 3));
-- without statistics only the unique index says something
SELECT expects($q$SELECT * FROM ei WHERE a::text || 'x' = '5x'$q$);
SELECT tablename, attname, inherited, null_frac FROM pg_stats WHERE tablename LIKE 'ei%';
ANALYZE ei;
SELECT tablename, attname, null_frac, avg_width, n_distinct, most_common_vals::text::varchar(60), array_length(most_common_freqs, 1), left(histogram_bounds::text, 60), round(correlation::numeric, 3)
  FROM pg_stats WHERE tablename LIKE 'ei\_%' ORDER BY 1, 2;
SELECT expects($q$SELECT * FROM ei WHERE b % 10 = 4$q$);
SELECT expects($q$SELECT * FROM ei WHERE b % 10 <> 4$q$);
SELECT expects($q$SELECT * FROM ei WHERE b % 10 IN (1, 2)$q$);
SELECT expects($q$SELECT * FROM ei WHERE b % 10 BETWEEN 2 AND 4$q$);
SELECT expects($q$SELECT * FROM ei WHERE b % 10 = 3$q$);
SELECT expects($q$SELECT * FROM ei WHERE n + 1 IS NULL$q$);
SELECT expects($q$SELECT * FROM ei WHERE n + 1 IS NOT NULL$q$);
SELECT expects($q$SELECT * FROM ei WHERE lower(t) > 'name4'$q$);
SELECT expects($q$SELECT * FROM ei WHERE lower(t) LIKE 'name4%'$q$);
SELECT expects($q$SELECT * FROM ei WHERE b % 10 = 4 OR n + 1 IS NULL$q$);
SELECT expects($q$SELECT * FROM ei WHERE NOT b % 10 = 4$q$);
SELECT expects($q$SELECT b % 10, count(*) FROM ei GROUP BY b % 10$q$);
SELECT expects($q$SELECT lower(t), b % 10, count(*) FROM ei GROUP BY 1, 2$q$);
SELECT expects($q$SELECT DISTINCT lower(t) FROM ei$q$);
CREATE TABLE ej (k int, s text);
INSERT INTO ej SELECT i, 'name' || i FROM generate_series(1, 100) i;
ANALYZE ej;
SELECT expects($q$SELECT * FROM ej JOIN ei ON lower(ei.t) = ej.s$q$);
SELECT expects($q$SELECT * FROM ej LEFT JOIN ei ON b % 10 = k$q$);
SELECT expects($q$SELECT lower(ei.t), count(*) FROM ej LEFT JOIN ei ON a = k GROUP BY 1$q$);
SELECT expects($q$SELECT * FROM ej x JOIN (ej LEFT JOIN ei ON a = ej.k) ON lower(ei.t) = x.s$q$);
-- a column list leaves the expressions alone, and so does a table without rows
ANALYZE ei (a);
SELECT count(*) FROM pg_stats WHERE tablename LIKE 'ei\_%';
ALTER TABLE ei ALTER b TYPE bigint;
SELECT tablename, attname FROM pg_stats WHERE tablename LIKE 'ei\_%' ORDER BY 1, 2;
REINDEX INDEX CONCURRENTLY ei_low;
DROP INDEX ei_low;
SELECT tablename, attname FROM pg_stats WHERE tablename LIKE 'ei\_%' ORDER BY 1, 2;
-- of an expression that fails, ANALYZE reports the error
CREATE TABLE ek (a int);
INSERT INTO ek SELECT generate_series(1, 4);
CREATE INDEX ek_i ON ek ((1 / (a - 5)));
ANALYZE ek;
SELECT n_distinct, histogram_bounds, most_common_vals FROM pg_stats WHERE tablename = 'ek_i';
BEGIN;
DROP INDEX ek_i;
SELECT count(*) FROM pg_stats WHERE tablename = 'ek_i';
ROLLBACK;
SELECT count(*) FROM pg_stats WHERE tablename = 'ek_i';
BEGIN;
INSERT INTO ek SELECT 10 FROM generate_series(1, 20);
ANALYZE ek;
SELECT n_distinct, most_common_vals FROM pg_stats WHERE tablename = 'ek_i';
ROLLBACK;
SELECT n_distinct, histogram_bounds, most_common_vals FROM pg_stats WHERE tablename = 'ek_i';
SELECT pg_restore_attribute_stats('schemaname', 'public', 'relname', 'ek_i', 'attname', 'expr', 'inherited', false, 'null_frac', 0.25::real, 'n_distinct', 3::real);
SELECT null_frac, n_distinct FROM pg_stats WHERE tablename = 'ek_i';
