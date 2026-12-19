# 0095\-0004b1/b2 — goopg as the `postgres` executable under pg\_ctl, and Unix\-domain sockets

Status: done \(2026\-12\-19\)\.

## Why

PostgreSQL's client tools start servers through `pg_ctl`, and `pg_ctl` execs the `postgres` that sits beside it\.
`pg_createsubscriber` \(start\_standby\_server\), the `pg_ctl` TAP tests and every `Cluster.pm`\-driven script depend on
that\. A faithful port of `pg_basebackup/t/040_pg_createsubscriber.pl` \(M0095\-0004b\) needs goopg to be that
`postgres`\.

## What landed

- **argv\[0\] dispatch** \(`cmd/goopg/postgres_personality.go`\)\. Invoked as `postgres`, goopg answers like the
  postmaster:
  - `-V`/`--version` prints `postgres (PostgreSQL) 18.3`, which `find_other_exec` compares;
  - `-C name` prints a parameter \(command line, then postgresql\.auto\.conf, then postgresql\.conf, then the boot value\);
  - the postmaster options goopg can honour \(`-D`, `-c name=value`, `--name=value`, `-p`, `-h`, `-k`, `-B`, `-N`,
    `-F`, `-i`, `-S`\) become `goopg start` settings, and the TCP listen address comes from port and
    listen\_addresses; `PGDATA` stands in for `-D`;
  - `postmaster.opts` is written as `CreateOptsFile` writes it, so `pg_ctl restart` and `pg_ctl status` work\.
- **postmaster\.pid in PostgreSQL's layout** \(`control.PIDFile.Marshal`\)\. The eight `LOCK_FILE_LINE_*` lines \(pid,
  data directory, start time in epoch seconds, port, socket directory, listen address, shared\-memory key, status
  padded to 8\) come first, then goopg's `host:port` and control\-socket lines\. `ParsePIDFile` also reads the old
  five\-line file\. Before this, `pg_ctl -w` never saw a ready server\.
- **Status line kept current**: the server rewrites line 8 whenever `PMStatus` changes \("starting" → "ready", or
  "standby"\), as `AddToDataDirLockFile(LOCK_FILE_LINE_PM_STATUS)` does; it never recreates a removed pidfile\.

## Tool directory

`pg_ctl` resolves its own symlinks before looking for `postgres` \(`find_my_exec`\), so a symlinked `pg_ctl` finds PG's
`postgres` in `local_install/bin` and starts real PostgreSQL\. A test tool directory therefore holds real copies of
`pg_ctl` and the other tools and a `postgres` link to goopg\.

## Verification

- `TestPgCtlDrivesGoopgAsPostgres`: real `pg_ctl` start \-w, status, restart, fast stop \(cluster "shut down", pidfile
  removed, status exit 3\), start, immediate stop \(cluster "in production"\)\.
- `TestPostgresPersonality` \(option mapping, precedence, `-V`, `-C`\), `TestPIDFileIsPGLayout` \(layout and legacy
  parse\)\.

## Not done \(ledger\)

- One TCP address only: a listen\_addresses list uses its first entry\.
- No "stopping" status at shutdown; the shared\-memory key line is zeros \(goopg has no SysV segment\)\.
- `--single`, `--boot`, `--describe-config` and the debug/planner switches are not implemented or are ignored\.

## 0004b2 — Unix\-domain client sockets \(done 2026\-12\-19\)

`pg_createsubscriber` starts its target with `-c listen_addresses='' -c unix_socket_permissions=0700 -c
unix_socket_directories='<dir>'` and connects only through the socket, so goopg now serves clients on Unix\-domain
sockets as pqcomm\.c's `StreamServerPort` does for AF\_UNIX \(`internal/postmaster/unix_sockets.go`\)\.

- `unix_socket_directories` \(boot value `/tmp`, DEFAULT\_PGSOCKET\_DIR\), `unix_socket_permissions` \(0777, octal\) and
  `unix_socket_group` are registered GUCs\. For each directory the server writes `<dir>/.s.PGSQL.<port>.lock`
  \(`CreateSocketLockFile`: pid, data directory, start time, port, directory; a live owner is refused with "lock file
  … already exists", a stale one replaced\), binds `<dir>/.s.PGSQL.<port>`, and applies the group and permissions\.
  A directory that fails is logged and skipped; with no socket at all the start fails\. A path longer than sun\_path
  is refused with PG's message\. Close removes the socket and the lock\.
- `listen_addresses = ''` opens no TCP listener\. The listeners are merged into one \(`multiListener`\) for the accept
  loop and the control plane\.
- postmaster\.pid line 5 names the first socket directory; line 6 is empty with no TCP listener, as in PG\.
- Connections arriving on a socket match `local` pg\_hba lines \(`connTypeFor`\)\.
- Verification: `TestUnixSocketLockAndListen`; `TestPgCtlDrivesGoopgAsPostgres` now ends with a sockets\-only start
  using pg\_createsubscriber's options, a psql query through the socket, a refused TCP connection and cleanup at
  stop\.
- Not done \(ledger\): `unix_socket_permissions` is a string GUC \(PG: integer with an octal show hook\); abstract\-namespace
  sockets \(`@dir`\) are not supported; the socket lock file is not re\-touched periodically \(PG's
  `TouchSocketLockFiles`\)\.

## 0004b — transcribing 040\_pg\_createsubscriber \(in progress\)

`TestPort_PgCreatesubscriber040Wire` \(gated `GOOPG_TAP_040`\) runs the real `pg_createsubscriber` from a tool directory
that holds copies of `pg_createsubscriber`, `pg_ctl`, `pg_resetwal` and `createdb` and a `postgres` that is goopg; each
node gets its own short Unix\-socket directory \(Cluster.pm's `$node->host`\)\. It counts the .pl's 44 assertions\.

Fixed while transcribing \(each one a step the script cannot pass without\):

- CREATE DATABASE's quoted\-name scanner \(`extractFirstIdentifierSpan`\) stopped at the first `"`, so `""` \(scan\.l
  xddouble\) truncated the name; createdb of a name holding a quote created a different database\.
- `max_active_replication_origins` \(PG 18, default 10\) is registered, so a postgresql\.conf that sets it starts\.
- `pg_control_system()` returns `pg_control_version`, `catalog_version_no`, `system_identifier` and
  `pg_control_last_modified` from the control file \(`pgControlSystemRow`, `planPgControlRecord`\)\.
- Harness: a server pg\_ctl starts from inside the tool inherits the tool's stdout/stderr, so the runner sets
  `cmd.WaitDelay`\.

Open \(M0095\-0004b3\): `pg_settings` is a static 62\-row list, not the GUC registry; `check_subscriber` finds none of the
settings it reads and the tool crashes before its exit cleanup, leaving the server it started running\.
