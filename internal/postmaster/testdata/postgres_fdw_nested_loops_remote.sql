CREATE SCHEMA r;
CREATE TABLE r.h1 (a int, b int, c text);
CREATE TABLE r.h2 (c text, a int, b int);
INSERT INTO r.h1 SELECT g % 5, nullif(g, 3), repeat(chr(96 + g), g) FROM generate_series(1, 8) g;
INSERT INTO r.h2 SELECT nullif(repeat(chr(104 + g), 9 - g), 'mmmm'), 5 + g % 5, g FROM generate_series(1, 8) g;
ANALYZE;
