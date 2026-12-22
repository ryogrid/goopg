-- The postgres_fdw extension as psql, the catalogs and the client commands
-- show it.
\pset null '(null)'
\dx
CREATE EXTENSION postgres_fdw;
\dx
\dx+ postgres_fdw
\df
\df+ postgres_fdw_handler
\dew+
SELECT * FROM pg_available_extensions WHERE name = 'postgres_fdw';
SELECT name, version, installed, superuser, trusted, relocatable, schema, requires
  FROM pg_available_extension_versions WHERE name = 'postgres_fdw' ORDER BY version;
SELECT * FROM pg_extension_update_paths('postgres_fdw') ORDER BY 1, 2;
SELECT extname, extowner::regrole, extnamespace::regnamespace, extrelocatable, extversion, extconfig, extcondition
  FROM pg_extension WHERE extname = 'postgres_fdw';
SELECT pg_describe_object(classid, objid, objsubid), pg_describe_object(refclassid, refobjid, refobjsubid), deptype
  FROM pg_depend
  WHERE refclassid = 'pg_extension'::regclass AND refobjid = (SELECT oid FROM pg_extension WHERE extname = 'postgres_fdw')
     OR classid = 'pg_extension'::regclass AND objid = (SELECT oid FROM pg_extension WHERE extname = 'postgres_fdw')
  ORDER BY 1, 2;
SELECT proname, prolang, probin, prosrc, proisstrict, proretset, provolatile, proparallel, prorettype::regtype,
       proargtypes, proallargtypes, proargmodes, proargnames, pronargdefaults
  FROM pg_proc WHERE proname LIKE 'postgres_fdw%' ORDER BY 1;
SELECT obj_description(oid, 'pg_extension') FROM pg_extension WHERE extname = 'postgres_fdw';
SELECT fdwname, fdwhandler::regproc, fdwvalidator::regproc, fdwacl, fdwoptions FROM pg_foreign_data_wrapper;

-- Creating it again
\set VERBOSITY verbose
CREATE EXTENSION postgres_fdw;
CREATE EXTENSION IF NOT EXISTS postgres_fdw;
CREATE EXTENSION IF NOT EXISTS postgres_fdw VERSION 'nosuch';
CREATE EXTENSION plpgsql;

-- Members cannot be dropped, the extension can
DROP FUNCTION postgres_fdw_handler();
DROP FUNCTION postgres_fdw_disconnect_all() CASCADE;
DROP FOREIGN DATA WRAPPER postgres_fdw;
DROP FOREIGN DATA WRAPPER postgres_fdw CASCADE;
DROP FUNCTION IF EXISTS postgres_fdw_validator(text[], oid);
CREATE SERVER s FOREIGN DATA WRAPPER postgres_fdw;
CREATE USER MAPPING FOR CURRENT_USER SERVER s;
CREATE FOREIGN TABLE ft (a int) SERVER s;
DROP EXTENSION postgres_fdw;
DROP EXTENSION postgres_fdw RESTRICT;
BEGIN;
DROP EXTENSION postgres_fdw CASCADE;
SELECT count(*) FROM pg_extension WHERE extname = 'postgres_fdw';
SELECT count(*) FROM pg_proc WHERE proname LIKE 'postgres_fdw%';
ROLLBACK;
SELECT count(*) FROM pg_proc WHERE proname LIKE 'postgres_fdw%';
SELECT srvname FROM pg_foreign_server;
\set VERBOSITY default
\dx+ postgres_fdw
DROP EXTENSION postgres_fdw CASCADE;
\dx
\df
\dew
\des
DROP EXTENSION postgres_fdw;
DROP EXTENSION IF EXISTS postgres_fdw;
DROP EXTENSION IF EXISTS postgres_fdw, nosuch;
SELECT count(*) FROM pg_depend WHERE deptype = 'e' AND objid >= 16384;

-- Versions
CREATE EXTENSION postgres_fdw VERSION '1.0';
\dx+ postgres_fdw
ALTER EXTENSION postgres_fdw UPDATE TO '1.1';
\dx+ postgres_fdw
\df postgres_fdw*
ALTER EXTENSION postgres_fdw UPDATE;
\dx+ postgres_fdw
\df postgres_fdw*
\set VERBOSITY verbose
ALTER EXTENSION postgres_fdw UPDATE;
ALTER EXTENSION postgres_fdw UPDATE TO '1.2';
ALTER EXTENSION postgres_fdw UPDATE TO '1.1';
ALTER EXTENSION postgres_fdw UPDATE TO 'a--b';
ALTER EXTENSION postgres_fdw UPDATE TO '1.1' TO '1.2';
ALTER EXTENSION nosuch UPDATE;
\set VERBOSITY default
DROP EXTENSION postgres_fdw;
CREATE EXTENSION postgres_fdw VERSION '1.0';
BEGIN;
ALTER EXTENSION postgres_fdw UPDATE;
\df postgres_fdw*
SAVEPOINT a;
DROP EXTENSION postgres_fdw;
\dx
ROLLBACK TO a;
\dx
ROLLBACK;
\dx+ postgres_fdw
\df postgres_fdw*
ALTER EXTENSION postgres_fdw UPDATE TO '1.2';
\dx+ postgres_fdw
DROP EXTENSION postgres_fdw;
CREATE EXTENSION postgres_fdw VERSION '1.1';
ALTER EXTENSION postgres_fdw UPDATE;
SELECT extversion FROM pg_extension WHERE extname = 'postgres_fdw';
DROP EXTENSION postgres_fdw;

-- Schemas
CREATE SCHEMA fdw;
CREATE SCHEMA other;
CREATE EXTENSION postgres_fdw WITH SCHEMA fdw VERSION '1.1';
\dx
\dx+ postgres_fdw
\df fdw.*
\dew
ALTER EXTENSION postgres_fdw SET SCHEMA other;
\dx
\dx+ postgres_fdw
\dew
ALTER EXTENSION postgres_fdw UPDATE;
\df other.*
ALTER EXTENSION postgres_fdw SET SCHEMA other;
\set VERBOSITY verbose
ALTER EXTENSION postgres_fdw SET SCHEMA nosuch;
ALTER EXTENSION nosuch SET SCHEMA public;
DROP SCHEMA other;
\set VERBOSITY default
DROP SCHEMA other CASCADE;
\dx
DROP SCHEMA fdw;
DROP SCHEMA public CASCADE;
CREATE EXTENSION postgres_fdw;
CREATE SCHEMA public;
CREATE EXTENSION postgres_fdw;

-- Privileges
CREATE ROLE regress_ext;
GRANT CREATE ON DATABASE postgres TO regress_ext;
SET ROLE regress_ext;
\set VERBOSITY verbose
ALTER EXTENSION postgres_fdw UPDATE;
ALTER EXTENSION postgres_fdw SET SCHEMA public;
ALTER EXTENSION postgres_fdw DROP FOREIGN DATA WRAPPER postgres_fdw;
DROP EXTENSION postgres_fdw;
COMMENT ON EXTENSION postgres_fdw IS 'x';
RESET ROLE;
DROP EXTENSION postgres_fdw;
SET ROLE regress_ext;
CREATE EXTENSION postgres_fdw;
RESET ROLE;
\set VERBOSITY default
\dx
DROP OWNED BY regress_ext;
DROP ROLE regress_ext;
