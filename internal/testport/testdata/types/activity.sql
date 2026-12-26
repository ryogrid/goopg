-- pg_stat_get_activity and the views over it
select datid=(select oid from pg_database where datname=current_database()), datname=current_database(), pid=pg_backend_pid(), leader_pid, usesysid, usename, client_hostname, state, backend_xid, query_id, query, backend_type from pg_stat_activity where pid=pg_backend_pid();
select datid is not null, a.pid=pg_backend_pid(), usesysid, state, query, wait_event_type, wait_event, ssl, sslversion, sslbits, gss_auth, gss_princ, gss_enc, leader_pid, query_id, backend_type from pg_stat_get_activity(pg_backend_pid()) a;
select count(*), count(distinct pid)>1 from pg_stat_get_activity(-5);
select count(*)>1 from pg_stat_get_activity(null);
select backend_start = (select backend_start from pg_stat_activity where pid=pg_backend_pid()) from pg_stat_get_activity(pg_backend_pid());
create role ract; set role ract;
select datname=current_database(), usename, state, query, backend_type from pg_stat_activity where pid=pg_backend_pid();
select count(*) from pg_stat_ssl;
reset role; grant pg_read_all_stats to ract; set role ract;
select datname=current_database(), usename, state, backend_type from pg_stat_activity where pid=pg_backend_pid();
select ssl, version, cipher, bits, client_dn, client_serial, issuer_dn from pg_stat_ssl where pid=pg_backend_pid(); select gss_authenticated, principal, encrypted, credentials_delegated from pg_stat_gssapi where pid=pg_backend_pid();
reset role; drop role ract;
