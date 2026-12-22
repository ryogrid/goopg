# The template has not changed.
SELECT extname FROM pg_extension ORDER BY 1
SELECT srvname, CASE srvname WHEN 's2' THEN srvoptions END FROM pg_foreign_server ORDER BY 1
SELECT count(*) FROM pg_user_mappings
SELECT * FROM v ORDER BY x
SELECT * FROM loc ORDER BY a
