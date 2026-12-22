\set VERBOSITY verbose
\set SHOW_CONTEXT never
CREATE ROLE alice; CREATE ROLE bob; CREATE ROLE grp;
\set QUIET on
GRANT grp TO bob;
\set QUIET off
 CREATE ROLE carol SUPERUSER;
CREATE FOREIGN DATA WRAPPER w;
CREATE SERVER s FOREIGN DATA WRAPPER w;
\pset null '<null>'
GRANT ALL ON SCHEMA public TO alice;
SELECT has_foreign_data_wrapper_privilege('alice', 'w', 'USAGE'), has_server_privilege('alice', 's', 'USAGE'),
       has_foreign_data_wrapper_privilege('w', 'USAGE'), has_server_privilege('s', 'usage with grant option');
GRANT USAGE ON FOREIGN DATA WRAPPER w TO alice WITH GRANT OPTION;
GRANT USAGE ON FOREIGN SERVER s TO grp;
SELECT has_foreign_data_wrapper_privilege('alice', 'w', 'USAGE WITH GRANT OPTION'), has_server_privilege('bob', 's', 'USAGE'),
       has_server_privilege('bob', 's', 'USAGE WITH GRANT OPTION, USAGE'), has_server_privilege('public', 's', 'USAGE');
SELECT has_foreign_data_wrapper_privilege(r.oid, f.oid, 'USAGE'), has_foreign_data_wrapper_privilege(r.oid, fdwname, 'USAGE'),
       has_foreign_data_wrapper_privilege(rolname, f.oid, 'USAGE'), has_foreign_data_wrapper_privilege(f.oid, 'USAGE')
  FROM pg_roles r, pg_foreign_data_wrapper f WHERE rolname IN ('alice', 'bob') AND fdwname = 'w' ORDER BY rolname;
SELECT has_server_privilege(r.oid, f.oid, 'USAGE'), has_server_privilege(r.oid, srvname, 'USAGE'),
       has_server_privilege(rolname, f.oid, 'USAGE'), has_server_privilege(f.oid, 'USAGE')
  FROM pg_roles r, pg_foreign_server f WHERE rolname IN ('alice', 'bob') ORDER BY rolname;
SELECT has_server_privilege('nobody', 's', 'USAGE');
SELECT has_server_privilege('nope', 'USAGE');
SELECT has_foreign_data_wrapper_privilege('nope', 'USAGE');
SELECT has_server_privilege('s', 'SELECT');
SELECT has_foreign_data_wrapper_privilege('alice', 1::oid, 'USAGE'), has_server_privilege('alice', 1::oid, 'USAGE'),
       has_server_privilege(1::oid, 'USAGE'), has_server_privilege(NULL, 'USAGE');
SELECT pg_typeof(has_server_privilege('s', 'USAGE'));
-- the ACL follows the owner
GRANT USAGE ON FOREIGN SERVER s TO alice, bob WITH GRANT OPTION;
ALTER SERVER s OWNER TO alice;
SELECT srvacl FROM pg_foreign_server;
SET ROLE bob;
GRANT USAGE ON FOREIGN SERVER s TO PUBLIC;
RESET ROLE;
SELECT srvacl FROM pg_foreign_server;
ALTER SERVER s OWNER TO bob;
SELECT srvacl FROM pg_foreign_server;
REVOKE USAGE ON FOREIGN SERVER s FROM PUBLIC;
SELECT srvacl FROM pg_foreign_server;
SELECT has_server_privilege('alice', 's', 'USAGE'), has_server_privilege('bob', 's', 'USAGE');
GRANT USAGE ON FOREIGN DATA WRAPPER w TO carol;
ALTER FOREIGN DATA WRAPPER w OWNER TO carol;
SELECT fdwacl FROM pg_foreign_data_wrapper WHERE fdwname = 'w';
BEGIN; ALTER FOREIGN DATA WRAPPER w OWNER TO postgres; ROLLBACK;
SELECT fdwacl FROM pg_foreign_data_wrapper WHERE fdwname = 'w';
-- what USAGE and ownership allow
SET ROLE alice;
CREATE SERVER sa FOREIGN DATA WRAPPER w;
CREATE FOREIGN TABLE ta (a int) SERVER s;
CREATE USER MAPPING FOR alice SERVER s;
CREATE USER MAPPING FOR bob SERVER sa;
CREATE USER MAPPING FOR CURRENT_USER SERVER sa;
RESET ROLE;
REVOKE USAGE ON FOREIGN DATA WRAPPER w FROM alice;
SELECT srvname, srvowner::regrole FROM pg_foreign_server ORDER BY 1;
SET ROLE alice;
CREATE SERVER sb FOREIGN DATA WRAPPER w;
ALTER SERVER sa OPTIONS (a '1');
ALTER SERVER sa RENAME TO sc;
ALTER SERVER sc OWNER TO bob;
ALTER SERVER s OPTIONS (a '1');
ALTER SERVER s RENAME TO sx;
DROP SERVER s;
GRANT USAGE ON FOREIGN SERVER s TO alice;
DROP USER MAPPING FOR bob SERVER sc;
DROP SERVER sc CASCADE;
RESET ROLE;
