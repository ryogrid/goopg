-- the hashed side of a join is a join that emits rows of its own hash table; big has more than min_parallel_table_scan_size
CREATE TABLE big (id int, k int, pad text);
INSERT INTO big SELECT g, g, repeat('x', 200) FROM generate_series(1, 60000) g;
CREATE TABLE small (id int, k int);
INSERT INTO small SELECT g, g * 40 FROM generate_series(1, 2000) g;
CREATE TABLE probe (id int, v int);
INSERT INTO probe SELECT g % 2000, g FROM generate_series(1, 20000) g;
ANALYZE big;
ANALYZE small;
ANALYZE probe;
SELECT count(*) FROM probe x JOIN (SELECT s.* FROM small s WHERE NOT EXISTS (SELECT 1 FROM big b WHERE b.k = s.k)) q ON q.id = x.id;
SELECT count(*), count(bk) FROM probe x JOIN (SELECT s.*, b.k AS bk FROM small s LEFT JOIN big b ON b.k = s.k) q ON q.id = x.id;
SELECT count(*), count(bk) FROM probe x JOIN (SELECT s.*, b.k AS bk FROM big b RIGHT JOIN small s ON b.k = s.k) q ON q.id = x.id;
SELECT count(*), count(bk) FROM probe x JOIN (SELECT s.id, b.k AS bk FROM small s FULL JOIN big b ON b.k = s.k) q ON q.id = x.id;
SELECT count(*) FROM probe x JOIN (SELECT s.* FROM small s WHERE EXISTS (SELECT 1 FROM big b WHERE b.k = s.k)) q ON q.id = x.id;
SELECT count(*) FROM probe x JOIN (SELECT s.id FROM small s JOIN big b ON b.k = s.k) q ON q.id = x.id;
