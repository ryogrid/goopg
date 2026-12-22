-- pg_prewarm: arguments with defaults, a function changed by an update script.
CREATE TABLE t AS SELECT generate_series(1, 1000) AS a;
CREATE EXTENSION pg_prewarm VERSION '1.1';
\dx+ pg_prewarm
\df
SELECT proparallel FROM pg_proc WHERE proname = 'pg_prewarm';
SELECT pg_get_functiondef('pg_prewarm'::regproc);
ALTER EXTENSION pg_prewarm UPDATE;
\dx+ pg_prewarm
\df
SELECT pg_prewarm('t') > 0 AS a, pg_prewarm('t', 'read') > 0 AS b, pg_prewarm('t', 'prefetch', 'main', 0, 1),
       pg_prewarm('t'::regclass, 'buffer', 'main', 2, 2);
SELECT pg_prewarm('t', 'bad');
SELECT pg_prewarm('t', NULL);
SELECT pg_prewarm(NULL);
SELECT pg_prewarm('t', 'buffer', 'bad');
SELECT library_name FROM (SELECT file_name AS library_name FROM pg_get_loaded_modules()) m WHERE library_name LIKE 'pg_prewarm%';
DROP EXTENSION pg_prewarm;
\df
DROP TABLE t;
