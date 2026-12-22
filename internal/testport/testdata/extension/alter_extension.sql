-- ALTER EXTENSION ... ADD / DROP, membership of other objects, and objects
-- that depend on members.
\set VERBOSITY verbose
CREATE EXTENSION postgres_fdw VERSION '1.1';
CREATE TABLE t (a int);
CREATE VIEW v AS SELECT 1 AS x;
CREATE SEQUENCE sq;
CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'select $1';
CREATE FUNCTION f2(int, text) RETURNS int LANGUAGE sql AS 'select $1';
CREATE PROCEDURE pr() LANGUAGE sql AS 'select 1';
CREATE TYPE mood AS ENUM ('a', 'b');
CREATE DOMAIN dom AS int;
CREATE SCHEMA sch;
CREATE FOREIGN DATA WRAPPER w;
CREATE SERVER sw FOREIGN DATA WRAPPER w;

ALTER EXTENSION postgres_fdw ADD TABLE t;
ALTER EXTENSION postgres_fdw ADD TABLE t;
ALTER EXTENSION postgres_fdw ADD VIEW v;
ALTER EXTENSION postgres_fdw ADD SEQUENCE sq;
ALTER EXTENSION postgres_fdw ADD FUNCTION f(int);
ALTER EXTENSION postgres_fdw ADD FUNCTION f2;
ALTER EXTENSION postgres_fdw ADD PROCEDURE pr();
ALTER EXTENSION postgres_fdw ADD TYPE mood;
ALTER EXTENSION postgres_fdw ADD DOMAIN dom;
ALTER EXTENSION postgres_fdw ADD SCHEMA sch;
ALTER EXTENSION postgres_fdw ADD FOREIGN DATA WRAPPER w;
ALTER EXTENSION postgres_fdw ADD SERVER sw;
\dx+ postgres_fdw

-- Errors
ALTER EXTENSION postgres_fdw ADD SCHEMA public;
ALTER EXTENSION postgres_fdw ADD EXTENSION plpgsql;
ALTER EXTENSION postgres_fdw ADD DATABASE postgres;
ALTER EXTENSION postgres_fdw ADD ROLE postgres;
ALTER EXTENSION postgres_fdw ADD INDEX i;
ALTER EXTENSION postgres_fdw ADD TABLE nosuch;
ALTER EXTENSION postgres_fdw ADD TABLE v;
ALTER EXTENSION postgres_fdw ADD FUNCTION nosuch(int, text);
ALTER EXTENSION postgres_fdw ADD FUNCTION nosuch;
ALTER EXTENSION postgres_fdw ADD TYPE nosuch;
ALTER EXTENSION postgres_fdw ADD SCHEMA nosuch;
ALTER EXTENSION postgres_fdw ADD FOREIGN DATA WRAPPER nosuch;
ALTER EXTENSION postgres_fdw ADD SERVER nosuch;
ALTER EXTENSION nosuch ADD TABLE t;
ALTER EXTENSION plpgsql ADD TABLE t;
ALTER EXTENSION plpgsql DROP TABLE t;

-- Members are protected
DROP TABLE t;
DROP VIEW v;
DROP SEQUENCE sq;
DROP FUNCTION f(int);
DROP PROCEDURE pr();
DROP TYPE mood;
DROP DOMAIN dom;
DROP SCHEMA sch;
DROP FOREIGN DATA WRAPPER w;
DROP SERVER sw;
DROP TABLE t CASCADE;

-- A member leads to the extension
CREATE FUNCTION h() RETURNS fdw_handler LANGUAGE c AS '$libdir/postgres_fdw', 'postgres_fdw_handler';
CREATE FOREIGN DATA WRAPPER w2 HANDLER h;
ALTER EXTENSION postgres_fdw ADD FOREIGN DATA WRAPPER w2;
DROP FUNCTION h();
BEGIN;
DROP FUNCTION h() CASCADE;
\dx
ROLLBACK;
\dx
ALTER EXTENSION postgres_fdw DROP FOREIGN DATA WRAPPER w2;
DROP FUNCTION h() CASCADE;

-- Leaving the extension
ALTER EXTENSION postgres_fdw DROP TABLE t;
ALTER EXTENSION postgres_fdw DROP TABLE t;
DROP TABLE t;
BEGIN;
ALTER EXTENSION postgres_fdw DROP FUNCTION f(int);
DROP FUNCTION f(int);
ROLLBACK;
DROP FUNCTION f(int);
ALTER EXTENSION postgres_fdw UPDATE;
\dx+ postgres_fdw
ALTER EXTENSION postgres_fdw DROP SCHEMA sch;
ALTER EXTENSION postgres_fdw DROP TYPE mood;
ALTER EXTENSION postgres_fdw DROP DOMAIN dom;
ALTER EXTENSION postgres_fdw SET SCHEMA sch;
SELECT p.proname, p.pronamespace::regnamespace FROM pg_proc p WHERE proname IN ('f', 'f2', 'pr') ORDER BY 1;
SELECT relname, relnamespace::regnamespace FROM pg_class WHERE relname IN ('v', 'sq') ORDER BY 1;
ALTER EXTENSION postgres_fdw SET SCHEMA public;
ALTER VIEW v SET SCHEMA sch;
ALTER EXTENSION postgres_fdw SET SCHEMA sch;
CREATE SCHEMA other;
ALTER EXTENSION postgres_fdw SET SCHEMA other;
ALTER EXTENSION postgres_fdw ADD SCHEMA other;
ALTER EXTENSION postgres_fdw ADD TYPE mood;
ALTER EXTENSION postgres_fdw ADD DOMAIN dom;
ALTER EXTENSION postgres_fdw SET SCHEMA other;

-- The members go with the extension
DROP EXTENSION postgres_fdw;
\dx
SELECT proname FROM pg_proc WHERE proname IN ('f', 'f2', 'pr', 'postgres_fdw_handler');
SELECT relname FROM pg_class WHERE relname IN ('v', 'sq');
SELECT typname FROM pg_type WHERE typname IN ('mood', 'dom');
\dew
\des
\dn

-- What DROP OWNED and role membership do with an extension
CREATE ROLE regress_ext_owner SUPERUSER;
SET ROLE regress_ext_owner;
CREATE EXTENSION postgres_fdw;
RESET ROLE;
ALTER ROLE regress_ext_owner NOSUPERUSER;
CREATE TABLE plain (a int);
SET ROLE regress_ext_owner;
ALTER EXTENSION postgres_fdw ADD TABLE plain;
RESET ROLE;
DROP OWNED BY regress_ext_owner;
\dx
DROP ROLE regress_ext_owner;
DROP TABLE plain;
