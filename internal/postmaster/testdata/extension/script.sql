CREATE EXTENSION nosuch
CREATE EXTENSION "a--b"
CREATE EXTENSION ext_a SCHEMA nosuch
CREATE EXTENSION ext_a VERSION '9'
CREATE EXTENSION ext_a VERSION '-1'
CREATE EXTENSION ext_a SCHEMA public SCHEMA public
CREATE EXTENSION ext_b
CREATE EXTENSION ext_b CASCADE
SELECT ext_b_f()
DROP EXTENSION ext_a
DROP EXTENSION ext_a, ext_b
CREATE SCHEMA s1
CREATE SCHEMA s2
CREATE EXTENSION ext_c SCHEMA s1 CASCADE
SELECT s1.ext_c_f()
SELECT extname, extnamespace::regnamespace, extrelocatable FROM pg_extension ORDER BY 1
SELECT pg_describe_object(classid, objid, 0), pg_describe_object(refclassid, refobjid, 0), deptype FROM pg_depend WHERE classid = 'pg_extension'::regclass ORDER BY 1, 2
SELECT proconfig FROM pg_proc WHERE proname = 'ext_c_path'
ALTER EXTENSION ext_a SET SCHEMA s2
ALTER EXTENSION ext_b SET SCHEMA s2
SELECT extname, extnamespace::regnamespace FROM pg_extension ORDER BY 1
DROP EXTENSION ext_a
DROP SCHEMA s2
DROP EXTENSION ext_a CASCADE
SELECT extname FROM pg_extension ORDER BY 1
CREATE EXTENSION ext_cyc1
CREATE EXTENSION ext_cyc1 CASCADE
CREATE EXTENSION ext_own SCHEMA s1
CREATE EXTENSION ext_own
SELECT ext_own_schema.ext_own_f()
ALTER EXTENSION ext_own SET SCHEMA s1
DROP EXTENSION ext_own
CREATE EXTENSION ext_own SCHEMA s1 CASCADE
SELECT extnamespace::regnamespace FROM pg_extension WHERE extname = 'ext_own'
DROP EXTENSION ext_own
CREATE EXTENSION ext_fixed SCHEMA s1
SELECT s1.ext_fixed_f()
ALTER EXTENSION ext_fixed SET SCHEMA s2
DROP EXTENSION ext_fixed
SHOW search_path
SHOW client_min_messages
CREATE EXTENSION ext_or
SELECT ext_or_f()
DROP EXTENSION ext_or
CREATE FUNCTION ext_or_f() RETURNS int LANGUAGE sql AS 'SELECT 0'
CREATE EXTENSION ext_or
CREATE EXTENSION ext_a
ALTER EXTENSION ext_a ADD FUNCTION ext_or_f()
CREATE EXTENSION ext_or
SELECT ext_or_f()
DROP EXTENSION ext_a
CREATE EXTENSION ext_cine
DROP EXTENSION ext_cine
CREATE FOREIGN DATA WRAPPER w
CREATE SERVER ext_cine_s FOREIGN DATA WRAPPER w
CREATE EXTENSION ext_cine
SELECT fdwname FROM pg_foreign_data_wrapper ORDER BY 1
DROP FOREIGN DATA WRAPPER w CASCADE
CREATE EXTENSION ext_a
CREATE EXTENSION ext_bad
ALTER EXTENSION ext_bad UPDATE TO 'syntax'
ALTER EXTENSION ext_bad UPDATE TO 'commit'
ALTER EXTENSION ext_bad UPDATE TO 'runtime'
ALTER EXTENSION ext_bad UPDATE TO 'nested'
ALTER EXTENSION ext_bad UPDATE TO 'alter'
ALTER EXTENSION ext_bad UPDATE TO 'self'
SELECT extversion FROM pg_extension WHERE extname = 'ext_bad'
SELECT proname FROM pg_proc WHERE proname LIKE 'ext_bad%'
CREATE FUNCTION later() RETURNS int LANGUAGE sql AS 'SELECT 1'
DROP FUNCTION later()
ALTER EXTENSION ext_bad UPDATE TO 'notice'
SELECT oid::regprocedure FROM pg_proc WHERE proname LIKE 'ext_bad%' ORDER BY 1
SELECT pg_describe_object(classid, objid, 0) FROM pg_depend WHERE refclassid = 'pg_extension'::regclass AND deptype = 'e' AND objid >= 16384 ORDER BY 1
DROP EXTENSION ext_bad
DROP EXTENSION ext_a
CREATE ROLE regress_plain
SET ROLE regress_plain
CREATE EXTENSION ext_a SCHEMA s1
CREATE EXTENSION ext_trust SCHEMA s1
CREATE EXTENSION ext_user SCHEMA s1
RESET ROLE
GRANT CREATE ON SCHEMA s1 TO regress_plain
DO $$ BEGIN EXECUTE 'GRANT CREATE ON DATABASE ' || quote_ident(current_database()) || ' TO regress_plain'; END $$
GRANT USAGE ON SCHEMA s1 TO regress_plain
SET ROLE regress_plain
CREATE EXTENSION ext_a SCHEMA s1
CREATE EXTENSION ext_trust SCHEMA s1
SELECT s1.ext_trust_f(), current_user
CREATE EXTENSION ext_user SCHEMA s1
ALTER EXTENSION ext_trust UPDATE TO '1.1'
SELECT extname, extowner::regrole, extversion FROM pg_extension ORDER BY 1
SELECT proname, proowner::regrole FROM pg_proc WHERE proname LIKE 'ext\_%' ORDER BY 1
SELECT fdwname, fdwowner::regrole FROM pg_foreign_data_wrapper
DROP EXTENSION ext_user
DROP EXTENSION ext_trust
RESET ROLE
SELECT extname FROM pg_extension
SELECT proname FROM pg_proc WHERE proname LIKE 'ext\_%' ORDER BY 1
BEGIN
CREATE EXTENSION ext_c CASCADE
SAVEPOINT a
DROP EXTENSION ext_c, ext_b
SELECT extname FROM pg_extension ORDER BY 1
ROLLBACK TO a
SELECT extname FROM pg_extension ORDER BY 1
SELECT ext_c_f()
ROLLBACK
SELECT extname FROM pg_extension ORDER BY 1
SELECT count(*) FROM pg_depend WHERE deptype = 'e' AND objid >= 16384
DROP OWNED BY regress_plain
DROP ROLE regress_plain
