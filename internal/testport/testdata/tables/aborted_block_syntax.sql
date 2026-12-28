-- A statement is parsed before a failed transaction block refuses it
BEGIN;
SELECT 1/0;
SELECT 1;
SELEC 1;
SELECT FROM WHERE;
SHOW work_mem;
SET work_mem = '1MB';
SELECT nosuch FROM nosuch;
SAVEPOINT a;
VACUUM;
COPY pg_class TO stdout;
SELECT 1; SELEC 2;
SELECT 1; SELECT 2;
ROLLBACK;
SELECT 1;
