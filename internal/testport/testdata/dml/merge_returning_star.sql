-- RETURNING * of a MERGE: the columns of the source, then those of the target,
-- where the source is a join that merges columns
CREATE TABLE f1 (id int, v int, w text);
CREATE TABLE f2 (id int, k int, x text);
CREATE TABLE f3 (y text, k int, id int);
INSERT INTO f1 SELECT i, i, 'a' || i FROM generate_series(1, 8) i;
INSERT INTO f2 SELECT i, i * 10, 'b' || i FROM generate_series(5, 12) i;
INSERT INTO f3 SELECT 'c' || i, i * 10, i FROM generate_series(7, 14) i;
MERGE INTO f1 t USING f2 b JOIN f3 c USING (id) ON t.id = c.id WHEN MATCHED THEN UPDATE SET v = b.k RETURNING *;
MERGE INTO f1 t USING f2 b JOIN f3 c USING (id) ON t.id = c.id AND c.id = 10 WHEN NOT MATCHED AND b.id > 9 THEN INSERT VALUES (id, c.k, b.x) RETURNING *;
MERGE INTO f1 t USING f2 b NATURAL JOIN f3 c ON t.id = b.id WHEN MATCHED THEN DELETE RETURNING merge_action(), *, t.*, b.*, old.v;
MERGE INTO f1 t USING (f2 b FULL JOIN f3 c USING (k, id)) ON t.id = id WHEN NOT MATCHED THEN INSERT VALUES (id, k, y) RETURNING *;
MERGE INTO f1 t USING (f2 JOIN f3 USING (id)) j ON t.id = j.id WHEN MATCHED THEN DO NOTHING WHEN NOT MATCHED BY SOURCE THEN DELETE RETURNING *;
MERGE INTO f1 t USING f3 c ON t.id = c.id WHEN MATCHED THEN UPDATE SET v = 0 RETURNING *;
SELECT * FROM f1 ORDER BY id, v;
DROP TABLE f1, f2, f3;
