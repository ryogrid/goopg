# setup
CREATE TABLE h (a int, b int, c text) PARTITION BY RANGE (a)
CREATE FOREIGN TABLE h1 PARTITION OF h FOR VALUES FROM (0) TO (5) SERVER s1 OPTIONS (schema_name 'r', async_capable 'true', fetch_size '3')
CREATE FOREIGN TABLE h2 (c text, a int, b int) SERVER s2 OPTIONS (schema_name 'r', async_capable 'false', fetch_size '4')
ALTER TABLE h ATTACH PARTITION h2 FOR VALUES FROM (5) TO (10)
CREATE TABLE l (x int, y text)
INSERT INTO l VALUES (1, 'one'), (4, 'four'), (6, NULL), (NULL, 'none'), (20, 'twenty')
ANALYZE l
SET enable_hashjoin = off
SET enable_mergejoin = off
SET enable_material = off
SET enable_memoize = off
# end setup
# the inner side is read again for each row, and returns its rows in the same memory
EXPLAIN (COSTS OFF) SELECT l.x, l.y, h.b, h.c FROM l LEFT JOIN h ON h.b > l.x
SELECT l.x, l.y, count(*), string_agg(concat(h.b, h.c, '-', substr(h.c, 2)), ' ' ORDER BY h.b, h.c) FROM l LEFT JOIN h ON h.b > l.x GROUP BY 1, 2 ORDER BY 1
SELECT l.x, string_agg(h.c, ',' ORDER BY h.c) FROM l JOIN h ON h.b >= l.x AND h.c <> l.y GROUP BY 1 ORDER BY 1
SELECT l.x, l.y FROM l WHERE EXISTS (SELECT 1 FROM h WHERE h.b > l.x AND length(h.c) > l.x) ORDER BY 1
SELECT l.x, l.y FROM l WHERE NOT EXISTS (SELECT 1 FROM h WHERE h.b > l.x) ORDER BY 1
SELECT l.x, count(*), string_agg(h.c || '-' || k.c, ' ' ORDER BY h.c, k.c) FROM l JOIN h1 h ON h.b > l.x JOIN h2 k ON k.b < h.b GROUP BY 1 ORDER BY 1
