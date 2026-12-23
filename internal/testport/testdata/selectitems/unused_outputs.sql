CREATE TABLE u (id int, k int, y text, big int8);
INSERT INTO u VALUES (1, 1, 'a', 9223372036854775807), (2, 1, 'b', 9223372036854775807), (3, 2, 'c', 1);
CREATE SEQUENCE us;
CREATE FUNCTION uboom(int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RAISE EXCEPTION 'boom %', $1; END $$;
-- computed outputs that nobody reads are not computed
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s ORDER BY 1;
SELECT count(*) FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s;
SELECT y FROM (SELECT uboom(id) AS e, y FROM u OFFSET 0) s ORDER BY 1;
SELECT e FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s;
SELECT s FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s;
SELECT s.* FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s;
SELECT b FROM (SELECT 10/(id-1), y FROM u OFFSET 0) s(a, b) ORDER BY 1;
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s WHERE s.e > 0;
-- keys of ORDER BY, GROUP BY and DISTINCT are computed
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u ORDER BY e LIMIT 5) s;
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u ORDER BY 1 LIMIT 5) s;
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u ORDER BY 10/(id-1) LIMIT 5) s;
SELECT y FROM (SELECT y, 10/(id-1) AS e FROM u ORDER BY y LIMIT 5) s;
SELECT y FROM (SELECT y, 10/(id-1) AS e FROM u ORDER BY id DESC LIMIT 5) s;
SELECT y FROM (SELECT DISTINCT y, 10/(id-1) AS e FROM u) s;
SELECT y FROM (SELECT DISTINCT ON (y) y, 10/(id-1) AS e FROM u) s ORDER BY 1;
SELECT count(*) FROM (SELECT 10/(id-1) AS e FROM u GROUP BY 1) s;
SELECT k FROM (SELECT k, 1/(sum(id)-3) AS e FROM u GROUP BY k) s ORDER BY 1;
SELECT count(*) FROM (SELECT 1/(count(*)-3) AS e FROM u) s;
SELECT y FROM (SELECT y, 1/(row_number() OVER (ORDER BY id)-1) AS e FROM u) s ORDER BY 1;
-- functions with side effects and set-returning ones stay
SELECT y FROM (SELECT nextval('us') AS e, y FROM u OFFSET 0) s ORDER BY 1;
SELECT nextval('us');
SELECT y FROM (SELECT id IN (0, nextval('us')) AS e, y FROM u OFFSET 0) s ORDER BY 1;
SELECT nextval('us');
SELECT y FROM (SELECT generate_series(1, 2) AS e, y FROM u OFFSET 0) s ORDER BY 1;
SELECT y FROM (SELECT generate_series(1, 2) + 1 AS e, y FROM u OFFSET 0) s ORDER BY 1;
-- common table expressions
WITH s AS (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) SELECT y FROM s ORDER BY 1;
WITH s AS MATERIALIZED (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) SELECT y FROM s ORDER BY 1;
WITH s AS (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) SELECT a.y FROM s a, s b WHERE a.y = b.y ORDER BY 1;
WITH s AS NOT MATERIALIZED (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) SELECT a.y FROM s a, s b WHERE a.y = b.y ORDER BY 1;
-- read by a neighbour, a sublink, a view, a lock
SELECT s.y, l.v FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s, LATERAL (SELECT s.e + 1 AS v) l;
SELECT y, (SELECT s.e) FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s;
SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u OFFSET 0) s JOIN (VALUES (1)) v(e) USING (e);
CREATE VIEW uv AS SELECT 10/(id-1) AS e, y FROM u OFFSET 0;
SELECT y FROM uv ORDER BY 1;
SELECT e FROM uv;
SELECT u.y FROM u JOIN (SELECT 10/(id-1) AS e, id FROM u OFFSET 0) s ON s.id = u.id ORDER BY 1 FOR UPDATE OF u;
INSERT INTO u (y) SELECT y FROM (SELECT 10/(id-1) AS e, y FROM u WHERE id < 3 OFFSET 0) s RETURNING y;
UPDATE u SET y = s.y FROM (SELECT 10/(id-1) AS e, y, id FROM u OFFSET 0) s WHERE s.id = u.id;
