CREATE SCHEMA r;
CREATE TABLE r.g (a int, b int GENERATED ALWAYS AS (a * 2) STORED, c int);
CREATE TABLE r.t (a int, s text, v text, w int);
INSERT INTO r.t VALUES (1, 'one', 'remote', 100), (2, 'two', 'remote', 100), (3, NULL, 'remote', 100), (4, 'Four', 'remote', 100);
CREATE TABLE r.cp (a int, x text, y text);
