CREATE SCHEMA r;
CREATE TABLE r.f (id int PRIMARY KEY, k int, v text);
INSERT INTO r.f SELECT g, g % 5, 'v' || g FROM generate_series(1, 12) g;
ANALYZE;
