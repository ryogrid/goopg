# The copy.
SELECT e.extname, n.nspname, extversion, obj_description(e.oid, 'pg_extension') FROM pg_extension e JOIN pg_namespace n ON n.oid = extnamespace ORDER BY 1
SELECT e.extname, pg_describe_object(classid, objid, 0) FROM pg_depend d JOIN pg_extension e ON e.oid = refobjid WHERE refclassid = 'pg_extension'::regclass AND deptype = 'e' ORDER BY 1, pg_describe_object(classid, objid, 0) COLLATE "C"
SELECT fdwname, fdwhandler::regproc, fdwvalidator::regproc, fdwacl, fdwoptions FROM pg_foreign_data_wrapper ORDER BY 1
SELECT srvname, fdwname, srvtype, srvversion, srvacl, CASE srvname WHEN 's2' THEN srvoptions END, obj_description(s.oid, 'pg_foreign_server') FROM pg_foreign_server s JOIN pg_foreign_data_wrapper f ON f.oid = srvfdw ORDER BY 1
SELECT srvname, usename, umoptions FROM pg_user_mappings ORDER BY 1, 2
SELECT relname, srvname, ftoptions FROM pg_foreign_table JOIN pg_class c ON c.oid = ftrelid JOIN pg_foreign_server s ON s.oid = ftserver ORDER BY 1
SELECT attname, attfdwoptions FROM pg_attribute WHERE attrelid = 'ft'::regclass AND attnum > 0 ORDER BY attnum
SELECT oprname, oprcode, oprcom::regoperator, oprnegate::regoperator, oprrest FROM pg_operator WHERE oid >= 16384 ORDER BY 1
SELECT proname, proacl, pronamespace::regnamespace FROM pg_proc WHERE oid >= 16384 ORDER BY proname COLLATE "C"
\sql SELECT * FROM ft WHERE x = 1
SELECT * FROM ft ORDER BY x
SELECT * FROM v ORDER BY x
SELECT f_row(loc) FROM loc ORDER BY a
SELECT f_view(v) FROM v ORDER BY x
SELECT 1 OPERATOR(ext.!==) 2
INSERT INTO loc (a) VALUES (3) RETURNING *
CREATE EXTENSION postgres_fdw
CREATE SERVER s2 FOREIGN DATA WRAPPER w3
DROP FUNCTION ext.postgres_fdw_handler()
DROP FUNCTION f_row(loc)
ALTER SERVER s2 OPTIONS (SET host 'other')
DROP FUNCTION f_view(v)
DROP EXTENSION plpgsql
SELECT to_regclass('v') IS NULL, to_regclass('loc') IS NULL
DROP EXTENSION postgres_fdw CASCADE
SELECT fdwname FROM pg_foreign_data_wrapper
SELECT srvname FROM pg_foreign_server
