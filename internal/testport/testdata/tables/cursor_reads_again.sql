-- A cursor over a long table gives rows back and reads them again when it is sent
-- back to them.
CREATE TABLE cr (a int, b text) WITH (autovacuum_enabled = off);
INSERT INTO cr SELECT i, 'b' || i FROM generate_series(1, 25000) i;
CREATE SEQUENCE sq;
BEGIN;
DECLARE c CURSOR FOR SELECT a, substr(b, 2) AS s FROM cr WHERE a % 5 > 0;
MOVE 15000 IN c;
FETCH 2 FROM c;
-- changes after the DECLARE are not seen
UPDATE cr SET b = 'new' || a WHERE a < 20;
DELETE FROM cr WHERE a BETWEEN 18000 AND 19000;
INSERT INTO cr VALUES (0, 'first');
FETCH BACKWARD 3 FROM c;
FETCH ABSOLUTE 12001 FROM c;
FETCH ABSOLUTE 3 FROM c;
FETCH 2 FROM c;
MOVE ALL IN c;
FETCH LAST FROM c;
MOVE FORWARD ALL IN c;
FETCH PRIOR FROM c;
CLOSE c;
-- from the end, and from the start again
DECLARE c CURSOR FOR SELECT a, b FROM cr;
MOVE ALL IN c;
FETCH 1 FROM c;
FETCH BACKWARD 2 FROM c;
MOVE FIRST IN c;
MOVE BACKWARD ALL IN c;
FETCH 2 FROM c;
MOVE 14000 IN c;
MOVE BACKWARD ALL IN c;
FETCH 1 FROM c;
MOVE 14000 IN c;
FETCH 0 FROM c;
FETCH RELATIVE 0 FROM c;
FETCH ABSOLUTE 14001 FROM c;
MOVE 14000 IN c;
FETCH ABSOLUTE 5 FROM c;
ROLLBACK;
-- the current row
BEGIN;
DECLARE c CURSOR FOR SELECT a FROM cr;
MOVE 13000 IN c;
MOVE 1 IN c;
UPDATE cr SET b = 'here' WHERE CURRENT OF c;
FETCH PRIOR FROM c;
UPDATE cr SET b = 'before' WHERE CURRENT OF c;
SELECT * FROM cr WHERE b IN ('here', 'before') ORDER BY a;
ROLLBACK;
-- a held cursor has all rows
BEGIN;
DECLARE c CURSOR WITH HOLD FOR SELECT a, b FROM cr;
MOVE 13000 IN c;
MOVE 1000 IN c;
COMMIT;
TRUNCATE cr;
FETCH 1 FROM c;
FETCH ABSOLUTE 2 FROM c;
FETCH LAST FROM c;
CLOSE c;
-- each row is computed once if it can be another one
INSERT INTO cr SELECT i FROM generate_series(1, 25000) i;
BEGIN;
DECLARE c SCROLL CURSOR FOR SELECT a, nextval('sq') FROM cr WHERE a % 5 > 0;
MOVE 15000 IN c;
MOVE 1000 IN c;
SELECT last_value FROM sq;
COMMIT;
DROP TABLE cr;
DROP SEQUENCE sq;
