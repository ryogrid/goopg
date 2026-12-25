CREATE SCHEMA r;
CREATE TABLE r.b (id int, k int, w int);
INSERT INTO r.b SELECT i, i % 5, nullif(i * 5 % 12, 3) FROM generate_series(1, 20) i;
ANALYZE r.b;
