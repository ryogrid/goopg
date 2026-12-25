-- EXCEPT, INTERSECT and UNION compare columns that the query above does not read
CREATE TABLE ea (id int, k int, s text);
INSERT INTO ea SELECT g, g % 3, CASE WHEN g = 10 THEN 'zz' ELSE 's' || g END FROM generate_series(1, 10) g;
SELECT t2.k FROM (SELECT count(*) AS k, max(s) AS s FROM ea EXCEPT SELECT id, s FROM ea) t2;
SELECT t2.k FROM (SELECT count(*) AS k, max(s) AS s FROM ea EXCEPT ALL SELECT id, s FROM ea) t2;
SELECT t2.k FROM (SELECT count(*) AS k, max(s) AS s FROM ea INTERSECT SELECT id, s FROM ea) t2;
SELECT t2.k FROM (SELECT count(*) AS k, max(s) AS s FROM ea UNION SELECT id, s FROM ea) t2 ORDER BY 1;
SELECT t2.k FROM (SELECT count(*) AS k, max(s) AS s FROM ea UNION ALL SELECT id, s FROM ea WHERE id < 3) t2 ORDER BY 1;
SELECT t2.k FROM ((SELECT count(*) AS k, max(s) AS s FROM ea UNION ALL SELECT id, s FROM ea) EXCEPT SELECT id, s FROM ea) t2 ORDER BY 1;
SELECT t2.k FROM (SELECT id AS k, max(s) AS s FROM ea GROUP BY id EXCEPT SELECT id, s FROM ea) t2 ORDER BY 1;
SELECT t2.k FROM (SELECT DISTINCT k, count(*) AS n FROM ea GROUP BY k, id % 2) t2 ORDER BY 1;
SELECT t2.k FROM (WITH w AS (SELECT count(*) AS k, max(s) AS s FROM ea) SELECT k, s FROM w WHERE s = 'zz') t2;
SELECT t2.k FROM (WITH w AS (SELECT count(*) AS k, max(s) AS s FROM ea) SELECT * FROM w EXCEPT SELECT id, s FROM ea) t2;
WITH w AS (SELECT count(*) AS k, max(s) AS s FROM ea EXCEPT SELECT id, s FROM ea) SELECT k FROM w;
CREATE VIEW ev AS SELECT count(*) AS k, max(s) AS s FROM ea EXCEPT SELECT id, s FROM ea;
SELECT k FROM ev;
SELECT count(*) FROM (SELECT max(s) FROM ea EXCEPT SELECT s FROM ea) t2;
SELECT 1 FROM ea WHERE EXISTS (SELECT max(s) FROM ea EXCEPT SELECT s FROM ea);
