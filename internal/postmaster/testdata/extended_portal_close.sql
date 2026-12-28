# setup
CREATE TABLE t (a int)
INSERT INTO t SELECT g FROM generate_series(1, 5) g
CREATE SERVER s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port ':port', dbname 'postgres', application_name 'shard')
CREATE USER MAPPING FOR CURRENT_USER SERVER s OPTIONS (user 'postgres')
CREATE FOREIGN TABLE f (a int) SERVER s OPTIONS (table_name 't', fetch_size '2')
# the remote connection is lost while a portal is open
\msg begin; bind p SELECT a FROM f; execute p 1; sync; query SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'shard'; close p; execute p 1; sync; query SELECT 1; query ROLLBACK
\msg begin; bind  SELECT a FROM f; execute  1; sync; query SELECT 'a query closes the unnamed portal'; query COMMIT
\msg begin; bind p SELECT a FROM f; bind  SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'shard'; execute p 1; execute  0; sync; query COMMIT; query SELECT 1
\msg begin; bind  SELECT a FROM f; execute  1; sync; bind p SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'shard'; execute p 0; bind  SELECT 1; execute  0; sync; query ROLLBACK
\msg begin; bind  SELECT a FROM f; execute  1; bind p SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'shard'; execute p 0; sync; query SELECT 1; query SELECT 2; query ROLLBACK
\msg begin; bind  SELECT a FROM f; execute  1; bind p SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'shard'; execute p 0; sync; query ROLLBACK; query SELECT 1
