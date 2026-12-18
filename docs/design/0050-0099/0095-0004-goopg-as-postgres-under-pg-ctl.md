# 0095\-0004b1 — goopg as the `postgres` executable under PostgreSQL's pg\_ctl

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

- Unix\-domain sockets: `listen_addresses=''` is refused \(M0095\-0004b2\); line 5 is empty\.
- One TCP address only: a listen\_addresses list uses its first entry\.
- No "stopping" status at shutdown; the shared\-memory key line is zeros \(goopg has no SysV segment\)\.
- `--single`, `--boot`, `--describe-config` and the debug/planner switches are not implemented or are ignored\.
