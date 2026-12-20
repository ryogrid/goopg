# 0095\-0004b1–b6, c1–c4, d1–d2 — goopg as the `postgres` executable under pg\_ctl, and Unix\-domain sockets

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

## 0004b — transcribing 040\_pg\_createsubscriber \(done 2026\-12\-19\)

`TestPort_PgCreatesubscriber040` \(ungated since the close\-out; it replaced the stub\) runs the real `pg_createsubscriber` from a tool directory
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

M0095\-0004b4 \(done\): publication and subscription names were bare identifiers only in the hand parser, so
`CREATE PUBLICATION "pub1"` \(pg\_createsubscriber quotes every name\) was a syntax error\. `parsePubSubName` now takes
gram\.y's ColId in CREATE PUBLICATION, CREATE/ALTER SUBSCRIPTION and their publication lists\.

M0095\-0004b5 \(done\): CREATE SUBSCRIPTION stored the session's database, but both pg\_subscription renderers printed
subdbid 5, so pg\_createsubscriber's lookup of its subscription \(joined to pg\_database by datname\) found nothing\.
`Subscription.DatabaseOID()` now feeds subdbid in the per\-connection rows, the initdb fallback view and the heap row\.

M0095\-0004b6 \(done\): pg\_createsubscriber sets the new subscription's start position with
`pg_replication_origin_advance('pg_<subid>', <lsn>)`, which goopg did not have\. goopg already kept origin progress
\(transam's replication\-state store, saved at checkpoint and moved by redo\) for the one origin each subscription owns,
and the apply launcher starts from it\. `expr_replorigin.go` adds `pg_replication_origin_advance` \(go\_backward: the
remote\_lsn is set, backwards too\), `pg_replication_origin_progress` and `pg_replication_origin_oid` with origin\.c's
prerequisite checks\. Not done \(ledger\): create/drop and the session/xact functions, and the XLOG\_REPLORIGIN\_SET
record\.

With 0004b6 the transcription passes 44/44\. Close\-out: the faithful function took the stub's name, runs ungated, and
the BB\-040 inventory row names it\.

## 0004b3 — pg\_settings from the GUC registry \(done 2026\-12\-19\)

`pg_settings` was a hand\-written list of 62 rows whose `setting` never followed SET or postgresql\.conf\.
pg\_createsubscriber's `check_subscriber` and `check_publisher` read their limits from it and crash on an empty result\.

- PostgreSQL builds the view with `show_all_settings` / `GetConfigOptionValues` \(guc\_funcs\.c\): one row per variable not
  marked `GUC_NO_SHOW_ALL`, in `guc_name_compare` order \(case\-insensitive: `data_sync_retry` before `DateStyle`\)\.
- The static columns — unit, category, short\_desc, extra\_desc, context, vartype, min\_val, max\_val, enumvals,
  boot\_val — are guc\_tables\.c data\. `scripts/gen-pg-settings-meta.py` captures them from a throwaway initdb of the
  oracle build into `internal/utils/misc/pg_settings_meta_gen.go` \(401 rows\)\. A PostgreSQL variable with no captured
  row is one PostgreSQL hides, so goopg hides it too\.
- The live columns come from goopg's registry: `SessionRegistry.PGSettingsRows` gives the session's effective value,
  the source \(`session` for SET, `client` for a startup\-packet value, the registry's source otherwise\) and the RESET
  value\. Numbers are shown in PostgreSQL's unit for the variable: goopg keeps `shared_buffers` in kB where PostgreSQL
  counts 8 kB blocks, and `wal_segment_size` as `16MB` where PostgreSQL shows bytes\. The octal\-mode variables keep their
  octal `setting` and show boot/reset\_val in decimal, as PostgreSQL does\.
- Where goopg accepts a different enum option set from the oracle build \(lz4, io\_uring\), goopg's list is shown\.
- Wiring: executor `Context.SettingsRows`, set on both the simple and the extended protocol path; the catalog's
  session\-less fallback uses `misc.DefaultPGSettingsRows` \(boot values\)\.
- Owner\-held boot divergences: `enable_partitionwise_join` / `_aggregate` boot `on` in goopg and `off` in PostgreSQL
  \(M0122\-0008 audit, owner decision\)\. The old rows showed `off`, which the pass\-required sysviews case depends on, so
  while a session has not SET them their row shows PostgreSQL's value\.
- Tests: `TestPGSettingsBootValuesMatchPostgres` checks every row's boot\_val/setting/reset\_val against PostgreSQL's
  boot\_val \(the known default divergences listed\); `TestPGSettingsSessionValues`; `TestPGSettingsHidesNoShowAll`;
  `TestPGSettingsOwnerHeldBoot`\.
- Regress: misc\_functions 183→179, psql 238→232 mismatch lines; sysviews still passes\.
- Not done \(ledger\): sourcefile/sourceline are NULL \(goopg does not record a setting's file and line\);
  `GUC_SUPERUSER_ONLY` rows are not hidden from roles without pg\_read\_all\_settings; pending\_restart is always `f`;
  `UPDATE pg_settings` \(the view's set\_config rule\) is not supported; database/role settings show `client` where
  PostgreSQL shows `database`/`user`\.

## 0004c1 — Parse reports analysis errors \(done 2026\-12\-19\)

psql's `\gdesc` prepares the query \(Parse \+ Describe\)\. PostgreSQL's exec\_parse\_message runs parse analysis, so
`SELECT error` fails at Parse with 42703 and the column's position, and `\errverbose` repeats it\. goopg stored the text
at Parse and its Describe swallowed planner errors \(NoData\), so nothing failed until Execute\.

- `analyzeAtParse` \(internal/postmaster/extended\.go\): for a query that parses as one SELECT, INSERT, UPDATE, DELETE or
  MERGE, Parse plans it \(goopg's analysis lives in the planner\) and returns a failure whose SQLSTATE is in class 42 as
  the Parse's ErrorResponse; the statement is not stored\. A statement already in the plan cache is not planned again\.
- The plan is not cached at Parse: Execute plans through `withTempAccessHook`, which records temp\-namespace access for
  PREPARE TRANSACTION, and a cached plan would skip it\.
- Left to Execute, as before: syntax errors \(goopg's string\-prefix fast paths take some statements the parser does not\),
  utility statements, and planning failures outside class 42\.
- Tests: `TestParseReportsAnalysisErrors`; pgbench `-M prepared` unchanged \(301 vs 283 tps on the same host\)\.

## 0004c2 — COPY FROM … \(DEFAULT 'string'\) \(done 2026\-12\-19\)

PostgreSQL 16 added the DEFAULT option: a COPY FROM field equal to the marker takes the column's default\.

- Validation \(internal/optimizer/copy\.go, copy\.c ProcessCopyOptions order\): conflicting duplicate; not in BINARY mode;
  no newline or carriage return; not with COPY TO; the marker may not contain the delimiter, nor in CSV the quote
  character, and may not equal the NULL string \(each against the effective TEXT/CSV defaults when not given\)\.
- Matching \(copy\_text\.go, copy\_csv\.go\): the RAW field is compared — before backslash processing in TEXT, with its
  quotes in CSV, so a quoted marker is data — and a NULL match wins, as in CopyReadAttributes\*\. A marked field
  skips the input function\.
- Filling \(copy\.go fillMarkedDefaults\): the listed column's DEFAULT is resolved once and evaluated per row, then
  coerced like the omitted\-column defaults; a column without one is 22P04 "unexpected default marker in COPY data"
  with PG's detail\.
- Tests: `TestCopyFromDefaultOption`, the DEFAULT rows of `TestValidateCopyOptions`\. Regress: copy 49→46, copy2
  225→193 mismatch lines\.

## 0004c3 — now\(\) \- pg\_stat\_activity\.backend\_start \(done 2026\-12\-19\)

Three defects stood between psql 001\_basic's `select now()-backend_start … from pg_stat_activity` and an interval:

- pg\_stat\_activity declared backend\_start, xact\_start, query\_start and state\_change as text holding RFC 3339 strings;
  they are timestamptz \(pg\_stat\_get\_activity\)\. The view now declares timestamptz and renders the registry's value in
  timestamptz\_in's form \(`activityTimestamptz`\), NULL when unset\.
- A virtual\-table cell of a timestamptz column was a string constant, so it neither did arithmetic nor followed the
  session TimeZone\. `TypedVirtualCell` now makes it its text cast to timestamptz \(every virtual view's timestamptz
  columns gain this — stats\_reset, the subscription statistics\)\.
- The analyzer typed now\(\) as unknown, so `now() - tscol` failed the numeric\-operand check even for a plain table
  column\. now\(\), CURRENT\_TIMESTAMP, transaction\_timestamp\(\), statement\_timestamp\(\) and clock\_timestamp\(\) are
  timestamptz, LOCALTIMESTAMP timestamp, CURRENT\_TIME timetz and LOCALTIME time, as in pg\_proc\.
- Tests: `TestNowIsTimestamptz`, timestamptz rows of `TestTypedVirtualCell`\. Regress date/time and statistics cases
  unchanged\.

## 0004c4 — COPY under the extended protocol \(done 2026\-12\-19\)

goopg refused COPY from an extended\-protocol Execute \("COPY is only supported in the simple query protocol"\)\. PG runs it
\(exec\_execute\_message → DoCopy\); psql in pipeline mode then sees the copy response, prints "COPY in a pipeline is not
supported, aborting connection" and drops the connection, and the backend, reading the next pipelined message while in
COPY IN, ends with FATAL "terminating connection because protocol synchronization was lost"\.

- `handleExecuteFrame` sends a COPY portal through the simple path's executor COPY dispatch in extended mode
  \(`copyExt`\): COPY TO STDOUT streams CopyOutResponse/CopyData/CopyDone and its CommandComplete; COPY FROM STDIN answers
  CopyInResponse and hands the message loop a copy\-in state \(`extendedState.pendingCopyIn`\)\. Neither writes
  ReadyForQuery; an error skips to the client's Sync\.
- COPY IN \(both protocols\) now follows copyfromparse\.c CopyGetData: Flush and Sync are ignored; any other message is
  ERROR 08P01 "unexpected message type 0x%02X during COPY from stdin", then FATAL "terminating connection because
  protocol synchronization was lost" \(logged at FATAL\), and the connection closes\.
- Tests: `TestExtendedProtocolCopy`\. psql 001\_basic reaches all 126 assertions and passes them\.

Close\-out of 0004c: `TestPort_Psql001Basic` \(internal/testport/psql\_001\_basic\_test\.go\) replaced the stub of the same
name and runs ungated; the P\-008 inventory row names it\.

## 0004d — psql 010\_tab\_completion \(done 2026\-12\-19\)

`TestPort_Psql010TabCompletion` \(linux; ungated since the close\-out, it replaced the stub\) drives an interactive psql built with readline on a
pseudo\-terminal opened through /dev/ptmx, as BackgroundPsql's interactive mode does \(stdin/stdout on the pty, stderr on
a pipe, the ready banner, query\_until\), and counts the \.pl's 89 assertions\. Completion depends on catalog queries psql
sends to the server\.

- 0004d1 \(done\): psql's timezone completion runs `SELECT quote_literal(name) FROM pg_catalog.pg_timezone_names() …`;
  goopg refused the SRF in FROM\. `pg_timezone_names()` is now a builtin SRF \(planner\_builtin\_srf\.go,
  builtin\_srf\_columns\.go, operators\_builtin\_srf\.go\) with the view's rows \(misc\.TimezoneNames\)\. 74/89\.
- 0004d2 \(done\): psql completes `set plpg<TAB>` from pg\_settings after a DO block loads PL/pgSQL\. The five
  pl\_handler\.c \_PG\_init parameters — plpgsql\.variable\_conflict \(enum, superuser\), print\_strict\_params,
  check\_asserts \(bool\), extra\_warnings / extra\_errors \(list, with plpgsql\_extra\_checks\_check\_hook's errors\) — are
  registered from boot \(PL/pgSQL is built in\), GUC\_NOT\_IN\_SAMPLE, and pg\_settings shows them under Customized
  Options with their descriptions\. The DO grammar takes LANGUAGE before or after the code \(gram\.y dostmt\_opt\_list\)\.
  89/89\.

## 0004f1 — goopg runs as initdb \(done 2026\-12\-19\)

- Why: `pg_ctl initdb` \(pg\_ctl 001 assertion 11, and every client\-tool TAP test that builds a cluster through
  pg\_ctl\) runs the `initdb` found beside pg\_ctl, after find\_other\_exec checks that `initdb -V` prints
  "initdb \(PostgreSQL\) 18\.3"\. goopg answered `unknown command "-V"`\.
- Design: `cmd/goopg/initdb_personality.go`\. When argv\[0\]'s base name is `initdb`, main dispatches to
  runAsInitdb, as it does for `postgres`\. `-V`/`--version` prints initdb's version line \(pgServerVersion is
  shared with the postgres personality\); `-?`/`--help` prints usage\. translateInitdbArgs maps initdb's command
  line onto `goopg init`: `-D dir`, `-Ddir`, `--pgdata[=]dir`, a positional DATADIR, and PGDATA as the
  fallback\. It knows which initdb options take a value, so their values are not mistaken for DATADIR\. With no
  data directory it prints initdb\.c's "initdb: error: no data directory specified" plus the hint and exits 1\.
- Result: pg\_ctl 001\_start\_stop went from 11/25 to 24/25\. The one remaining failure, check\_mode\_recursive
  0750/0640, is 0004f2\.
- Residual \(ledgered\): the other initdb options \(\-E, \-\-locale\*, \-U, \-A, \-g, \-\-no\-sync, …\) go to goopg
  init unchanged, and goopg init does not honour them the way initdb does\. The progress and "Success\." text
  is goopg init's, not initdb's\.

## 0004f2 — data directory group access \(done 2026\-12\-19\)

- Why: pg\_ctl 001 runs chmod\_recursive\(data, 0750, 0640\), then `pg_ctl start`, then check\_mode\_recursive\(data,
  0750, 0640\)\. goopg created postmaster\.pid and every pg\_internal\.init at 0600\.
- Design: the new leaf package `internal/common/fileperm` is src/common/file\_perm\.c\. It holds
  SetDataDirectoryCreatePerm, GetDataDirectoryCreatePerm, File\(\) \(pg\_file\_create\_mode\), Dir\(\)
  \(pg\_dir\_create\_mode\) and ModeMask\(\) \(pg\_mode\_mask\)\. `goopg start` does checkDataDir's part before it
  creates postmaster\.pid: SetDataDirectoryCreatePerm\(the data directory's st\_mode\), umask\(pg\_mode\_mask\), and
  data\_directory\_mode = pg\_dir\_create\_mode\. The umask is set only in the server binary; in\-process test
  servers keep the test process's umask and the owner modes\.
- Server\-side creators under internal/ now pass fileperm\.File\(\) / fileperm\.Dir\(\) instead of literal 0o600 /
  0o700\. That covers the os\.OpenFile / os\.WriteFile / os\.Mkdir\[All\] calls and the CreateTemp\-then\-rename
  writers \(FSM, VM, slot state, initdb's atomic writer\, which now chmod to File\(\)\)\. The tablespace location is
  chmodded to Dir\(\), as create\_tablespace\_directories does\.
- Also: the server ignores SIGPIPE \(PostmasterMain pqsignal\(SIGPIPE, SIG\_IGN\)\)\. A server started by
  `pg_ctl restart` without \-l inherits pg\_ctl's stdout and stderr\. Once that reader closed, the shutdown log
  write killed the Go process, which left postmaster\.pid behind, and the test's final `pg_ctl stop` reported
  "server does not shut down"\.
- Result: pg\_ctl 001\_start\_stop 25/25, with the final system\_or\_bail stop passing\.
- Residual \(ledgered\): checkDataDir's FATALs \(invalid permissions, wrong ownership, not a directory\) are not
  raised\. `goopg init -g` still relaxes the finished tree instead of creating at the group modes\. Base\-backup
  tar members carry a fixed 0600 rather than the file's mode\.

## 0004f — pg\_ctl 001\_start\_stop faithful port \(done 2026\-12\-19\)

- TestPort\_PgCtl001StartStop \(internal/testport/pgctl\_001\_start\_stop\_test\.go\) replaces the cluster\-helper
  stub and runs ungated: 25/25\. It uses the real pg\_ctl with goopg as `postgres` \(0004b1\) and `initdb`
  \(0004f1\)\. It covers the group\-access modes \(0004f2\) and a server that survives losing its inherited stdout
  \(SIGPIPE ignored, 0004f2\)\.

## 0004g — pg\_ctl 003\_promote faithful port \(done 2026\-12\-19\)

- TestPort\_PgCtl003Promote \(internal/testport/pgctl\_003\_promote\_test\.go\) replaces the CHECKPOINT stub
  TestPort\_PgCtl003PromoteAdapted: 12/12 on the first run, with no engine change\. The real pg\_ctl promote
  reports its three failures against goopg as against PostgreSQL: the missing directory, the missing PID file,
  and "not in standby mode", which pg\_ctl reads from pg\_control's state on a primary\. On a streaming standby,
  `--no-wait` promote \(the promote signal file plus SIGUSR1\) is followed by polling, and the default promote
  waits until pg\_control reports DB\_IN\_PRODUCTION\.

## 0004h1 — logging collector: GUCs, the stderr log file, current\_logfiles \(done 2026\-12\-19\)

- Why: pg\_ctl 004\_logrotate appends logging\_collector = on and log\_destination = 'stderr, csvlog, jsonlog', and
  goopg refused to start \(unknown parameter\)\. The test then reads $PGDATA/current\_logfiles\.
- GUCs registered with guc\_tables\.c contexts and defaults: logging\_collector \(postmaster\), log\_destination
  \(check\_log\_destination over SplitIdentifierString: stderr/csvlog/jsonlog/syslog, "Unrecognized key word"\),
  log\_directory, log\_filename, log\_rotation\_age \(1d, min\), log\_rotation\_size \(10MB, kB\) and
  log\_truncate\_on\_rotation\. They are also in the sample file\. misc\.SplitIdentifierList is varlena\.c
  SplitIdentifierString\.
- The collector: the new package internal/postmaster/syslogger\. `goopg start` removes a stale current\_logfiles
  after creating postmaster\.pid, as PostmasterMain does\. With logging\_collector on, it prints PG's "redirecting log
  output to logging collector process" and HINT, then calls Start, which is SysLogger\_Start\. Start creates
  log\_directory, opens log\_directory/strftime\(log\_filename\) in log\_timezone \(logfile\_getname, pg\_strftime\)
  for append at log\_file\_mode \| S\_IWUSR, and dup2s it onto fds 1 and 2\. It then writes current\_logfiles through a
  \.tmp file and rename, as update\_metainfo\_datafile does\.
- Why a dup2 instead of a process: goopg's backends are goroutines of one process, so pointing the process's stdout
  and stderr at the file captures the same output that PG's syslogger pipe collects\.
- Residual \(ledgered\): no rotation yet \(h5\), stderr only \(h3\), and the records are goopg's slog text rather than
  PG's elog stderr format\. The collector does not forward the syslog destination\.

## 0004h2 — server log: ERROR and STATEMENT lines \(done 2026\-12\-19\)

- Why: pg\_ctl 004 waits for "division by zero" and "syntax error" in the collector's file\. goopg wrote no
  server\-log line for a failed statement\.
- Design: Server\.logStatementError \(internal/postmaster/server\_log\.go\) is elog\.c send\_message\_to\_server\_log
  for a statement's ERROR in stderr format\. It writes "<log\_line\_prefix>ERROR:  msg", then DETAIL and HINT
  \(dropped when log\_error\_verbosity is terse; verbose puts the SQLSTATE before the message\), then
  "STATEMENT:  query" when log\_min\_error\_statement allows it\. The thresholds follow is\_log\_level\_output over
  server\_message\_level\_options \(log\_min\_messages, and the newly registered log\_min\_error\_statement, default
  error\)\.
- The two central error writers call it: writeQueryError \(simple protocol\) and writeExtendedMessageError\.
  The output goes to Config\.ServerLog, which `goopg start` sets to stderr, the collector's file when
  logging\_collector is on\. It is nil in embedded and test servers\.
- The backend's pid, user, database, application name and query come from its pg\_stat\_activity slot
  \(ActivityRegistry\.LogContext\), found through the goroutine's registration\. noteDebugQuery records the query
  text before parsing, as exec\_simple\_query and exec\_parse\_message set debug\_query\_string\. A parse error
  therefore has a STATEMENT line, and pg\_stat\_activity\.query shows the failed text\. The backend state is
  unchanged\.
- Residual \(ledgered\): the thresholds and log\_line\_prefix come from the server's settings, not the
  session's; only statement ERRORs are logged \(no WARNING/LOG/FATAL through this path\); there are no CONTEXT or
  QUERY lines\.

## 0004h3 — csvlog and jsonlog destinations \(done 2026\-12\-19\)

- When log\_destination lists csvlog or jsonlog, syslogger\.Start also opens the same log\_filename with \.csv and
  \.json in place of \.log \(logfile\_getname's suffix rule\)\. current\_logfiles gets their lines in PG's order:
  stderr, csvlog, jsonlog\.
- logStatementError builds a syslogger\.Record next to the stderr text and hands it to Config\.LogRecords, which
  is the collector\. FormatCSV is write\_csvlog's 26 fields, with appendCSVLiteral quoting and empty fields for
  NULLs\. FormatJSON is write\_jsonlog's keys in order, leaving out absent ones\. Each pid counts its own line
  numbers\. session\_id is "%x\.%x" of the backend start and pid, and backend\_type is GetBackendTypeDesc text\.
- Result: pg\_ctl 004 0/14 → 8/14\. The remaining six are pg\_current\_logfile \(h4\)\.
- Residual \(ledgered\): remote host, ps display, vxid, txid, CONTEXT, internal query, cursor position, location,
  leader pid and query id are left empty or 0\. Only statement ERRORs produce records\. The records bypass
  log\_destination's stderr choice \(the stderr text is always written\)\.

## 0004h4 — pg\_current\_logfile\(\[text\]\) \(done 2026\-12\-19\)

- evalPgCurrentLogfile \(internal/executor/expr\_current\_logfile\.go\) is misc\.c pg\_current\_logfile\. It reads
  ctx\.DataDir/current\_logfiles and returns the path on the first line, or on the line for the requested format\.
  It returns NULL when the file is missing \(no collector\) or has no such line\. Any format other than stderr,
  csvlog or jsonlog raises 22023 "log format \.\.\. is not supported" with PG's hint\. The planner types it text
  \(pg\_proc oids 3800/3801\)\.
- Result: pg\_ctl 004 14/14\. The run still waits 180 s for a rotation that h5 has to provide\.
- Residual \(ledgered\): PG revokes EXECUTE on pg\_current\_logfile from PUBLIC \(system\_functions\.sql\); goopg
  does not\.

## 0004h5 — pg\_ctl logrotate \(done 2026\-12\-19\)

- pg\_ctl logrotate writes $PGDATA/logrotate and sends the postmaster SIGUSR1\. With the collector running,
  `goopg start` handles SIGUSR1\. syslogger\.CheckLogrotateSignal removes the file and reports whether it was
  there \(postmaster\.c CheckLogrotateSignal\); if it was, Collector\.Rotate runs logfile\_rotate for a requested
  rotation\.
- Rotate reopens each open destination at strftime\(log\_filename\) for the current time, dup2s the new stderr
  file onto fds 1 and 2, closes the old files, and rewrites current\_logfiles\. A rotation within the same second
  reopens the same name in append mode\. log\_truncate\_on\_rotation is for time\-based rotation only, so it does not
  apply\.
- Result: pg\_ctl 004 14/14 in 5 s, against the rotated files\.
- Residual \(ledgered\): no time\- or size\-based rotation \(log\_rotation\_age/size timers, and the
  log\_truncate\_on\_rotation that goes with them\); no pg\_rotate\_logfile\(\); without the collector the
  logrotate file is not removed\. SIGUSR1's other postmaster signals are not routed here; promote stays
  file\-polled\.

## 0004h — pg\_ctl 004\_logrotate faithful port \(done 2026\-12\-19\)

- TestPort\_PgCtl004Logrotate \(internal/testport/pgctl\_004\_logrotate\_test\.go\) replaces the
  truncate/reload/checkpoint stub and runs ungated: 14/14 in about 4 s\. It needed the five children above: the
  logging collector \(h1\), ERROR/STATEMENT server\-log lines \(h2\), csvlog/jsonlog \(h3\), pg\_current\_logfile
  \(h4\) and pg\_ctl logrotate \(h5\)\.

## 0004i1 — session\-local pg\_temp enum types \(done 2026\-12\-19\)

- Why: pgbench 001's "concurrent OID generation" runs `CREATE TYPE pg_temp.e AS ENUM (…); DROP TYPE pg_temp.e;` from
  five clients\. goopg kept one enum per name per database, ignoring the schema, so four clients failed with "type
  \\"e\\" already exists"\.
- Design \(internal/catalog/temp\_enum\.go\): an enum created in pg\_temp is registered under a key that includes its
  owning session \("s<id>"\)\. It records the creating backend's id \(the gls label every connection carries\) and the
  session's pg\_temp\_N namespace OID\. LookupEnum and DropEnum check the calling backend's temp enum before the
  permanent one, because pg\_temp leads the type search path\. The name\-only fallback scan skips other backends'
  temp enums\. DropSessionTempObjects \(backend exit\) removes the session's temp enums\.
- DROP TYPE pg\_temp\.x only ever drops the session's temp enum; it no longer falls through to a permanent enum of
  the same name\.
- Temp enums get no pg\_type/pg\_enum heap rows, so a restart cannot bring them back as permanent types\.
- Residual \(ledgered\): pg\_type/pg\_enum queries do not show temp enums; a `'x'::pg_temp.e` cast does not resolve;
  temp domains and composite types are still shared by name; without a backend id \(gls unavailable\) every temp
  enum is visible to every caller\.

## 0004i2 — UNLOGGED leaf partitions \(done 2026\-12\-19\)

- validatePartitionChild refused every `CREATE UNLOGGED TABLE … PARTITION OF` with "partitioned tables cannot be
  unlogged"\. PG's DefineRelation refuses only an unlogged partitioned table \(relkind RELKIND\_PARTITIONED\_TABLE\)\.
  A leaf partition may be unlogged, and pgbench \-i \-\-unlogged\-tables \-\-partitions creates its accounts partitions
  that way\. The check now applies only when the partition is itself partitioned \(PARTITION BY\); the leaf takes
  relpersistence u through execCreateTable's existing unlogged path, including its init fork\.

## 0004i3 — array\_position / array\_positions \(done 2026\-12\-19\)

- pgbench's partition probe \(pgbench\.c\) calls `pg_catalog.array_position(pg_catalog.current_schemas(true),
  n.nspname)` before every benchmark run; goopg had no implementation\.
- evalArrayPosition / evalArrayPositions \(internal/executor/expr\_array\_position\.go\) are arrayfuncs\.c
  array\_position\_common\. Subscripts follow the array's lower bound \(an explicit "\[lb:ub\]=" prefix\)\. NULL
  matches NULL, but a quoted "NULL" element is a string\. The optional start subscript skips earlier elements,
  and a NULL start is 22004 "initial position must not be null"\. A multidimensional array raises 0A000\.
  array\_positions returns an int4\[\] of every match, '\{\}' when there is none\. The planner types them int4 and
  int4\[\]\.
- Result: regress arrays 747 → 680 mismatch lines; all 21 array\_position queries match\.
- Residual \(ledgered\): elements are compared as text, or numerically for integer/numeric targets, rather than
  through the element type's equality operator\.

## 0004i4a — log\_parameter\_max\_length GUCs and the portal\-parameter CONTEXT \(done 2026\-12\-19\)

- log\_parameter\_max\_length \(SUSET, default \-1\) and log\_parameter\_max\_length\_on\_error \(USERSET, default 0\)
  are registered with guc\_tables\.c ranges and byte units\.
- An Execute error on a portal with bind parameters gets params\.c ParamsErrorCallback's outermost CONTEXT line,
  "unnamed portal with parameters: $1 = '…', $2 = NULL" or `portal "p" with parameters: …`, when the session's
  log\_parameter\_max\_length\_on\_error is not 0\. portalParamsContext builds it like BuildParamLogString, and
  quotedParamValue is appendStringInfoStringQuoted: quotes doubled, value clipped to N bytes at a character
  boundary with "\.\.\."\.
- extendedQueryError / extendedMessageError now carry Context: the executor's ExecError\.Context, plus Hint, which
  newExtendedQueryError used to drop\. It is sent as the W field and logged by logStatementError as a CONTEXT line
  \(later lines tab\-indented, as append\_with\_tabs does\)\.
- Remaining i4 children: the JSON parser's context \(i4b\), DETAIL Parameters on statement/duration logging \(i4c\),
  and Bind\-time typinput with the per\-parameter context \(i4d\)\.

## 0004i4b — JSON input errors: jsonapi\.c DETAIL and CONTEXT \(done 2026\-12\-19\)

- goopg validated json/jsonb input with encoding/json and reported only "invalid input syntax for type json"\.
  internal/executor/json\_lex\.go ports the non\-incremental lexer and recursive\-descent parser of
  src/common/jsonapi\.c \(json\_lex, json\_lex\_string, json\_lex\_number, parse\_object/array/scalar,
  report\_parse\_error\)\. It runs only after encoding/json rejects the input\.
- jsonInputError then builds json\_errsave\_error's error: 22P02, or 22P05 for \\u0000 under jsonb's
  need\_escapes\. DETAIL is json\_errdetail's text \(Token "…" is invalid, Expected … but found "…", The input string
  ended unexpectedly, escape and surrogate messages\)\. CONTEXT is report\_json\_context: line N from the start of
  the line up to the offending token, at most 50 bytes, with "\.\.\." prefix and suffix\.
- validateJSONText \(json, need\_escapes off\) and canonicalizeJSONB \(jsonb, on\) use it\. The Execute path
  appends the portal\-parameter context after it, so pgbench sees PG's two\-line CONTEXT\.
- Result: regress json 1185→1133, jsonb 2473→2421, json\_encoding 71→59\.
- Residual \(ledgered\): json operators that de\-escape strings \(\-\>\>, json\_out paths\) do not raise the surrogate
  errors; there is no stack\-depth error for deep nesting \(max\_stack\_depth\); a runtime cast of a column value
  still reports an error position\.

## 0004i4c — extended\-protocol duration lines with DETAIL Parameters \(done 2026\-12\-19\)

- PG's exec\_parse\_message, exec\_bind\_message and exec\_execute\_message each call check\_log\_duration\. With
  log\_min\_duration\_statement met, they log "duration: %\.3f ms  parse|bind|execute <stmt>\[/portal\]: query"\. Bind and
  Execute add errdetail\_params' "DETAIL:  Parameters: $1 = '…', …", built with log\_parameter\_max\_length, and none
  at 0\. goopg logged only an slog "duration" record per Execute\.
- Server\.logExtendedDuration \(server\_log\.go\) writes those lines in elog stderr format to Config\.ServerLog\. The
  handlers time themselves and log on success: handleParseFrame \(no parameters\), handleBindFrame \(now takes the
  session\) and handleExecuteFrame\. buildParamLogString is shared with the portal\-parameter CONTEXT\.
- serverLogPrefix factors out the log\_line\_prefix expansion that logStatementError used\.
- Residual \(ledgered\): log\_duration and log\_statement are not routed through this path; the old slog duration
  record is still written too; an Execute that suspends on a row limit is not distinguished \("execute fetch
  from"\)\.

## 0004i4d — Bind\-time parameter input \(done 2026\-12\-19\)

- PG's exec\_bind\_message runs each text\-format parameter through its type's input function, so a bad value fails
  at Bind with bind\_param\_error\_callback's CONTEXT "unnamed portal parameter $2 = '1a'" \(or `portal "p"
  parameter …`\)\. The value is quoted and clipped by log\_parameter\_max\_length\_on\_error\. goopg kept Bind values as
  raw text and failed later, at Execute\.
- At Parse, goopg records each parameter's type \(bindParamTypes, internal/postmaster/bind\_param\_types\.go\): a
  declared Parse OID, else the first explicit `$N::type` cast in the statement \(found by walking the parse tree\)\.
  At Bind, executor\.ValidateBindParamInput runs that type's input conversion \(evalCast from text\)\. A failure
  returns the input error with that context; the executor still converts again at Execute\.
- Only built\-in types that need neither the catalog nor a session setting are checked: integers, numeric, floats,
  bool, uuid, oid, json, jsonb\. Date/time input depends on DateStyle, TimeZone and IntervalStyle, so it stays at
  Execute\.
- Residual \(ledgered\): parse analysis does not yet type parameters from other contexts \(comparisons, INSERT
  targets, function arguments\); ParameterDescription still reports unspecified \(0\) types\.

## 0004i5a — pipeline implicit block and PreventInTransactionBlock \(done 2026\-12\-19\)

- PG's exec\_execute\_message leaves XACT\_FLAGS\_PIPELINING set when a non\-transaction\-control statement completes,
  and start\_xact\_command then opens an implicit transaction block for what follows before Sync\. The first
  statement of a pipeline is not in a block \(SET LOCAL warns, VACUUM runs, LOCK fails\); the later ones are \(no
  warning, VACUUM and REINDEX CONCURRENTLY fail, LOCK runs\)\.
- SessionRegistry has a pipelining flag that InTransactionBlock includes\. handleExecuteFrame sets it after a
  completed non\-transaction\-control statement, and Sync clears it\. Every IsTransactionBlock consumer sees the
  pipeline's block that way: the SET LOCAL checks, ctx\.InTransactionBlock, and LOCK \(which now also honours an
  implicit block\)\.
- executor\.preventInTransactionBlock is xact\.c PreventInTransactionBlock: 25001 "%s cannot run inside a
  transaction block" in an explicit or implicit block, and "%s cannot be executed from a function" in a routine\.
  The VACUUM command and REINDEX CONCURRENTLY / DATABASE / SCHEMA / SYSTEM now call it; goopg had no such check
  before, even inside BEGIN\.
- Result: regress create\_index 617→613 and transactions 186→184; pgbench 001's four pipeline assertions pass\.
- Remaining: the statements still commit one by one \(i5b\)\.

## 0004i6 — Parse reports syntax errors \(done 2026\-12\-19\)

- exec\_parse\_message runs raw\_parser, so a query that does not parse fails at Parse, and the statement is
  never stored\. pgbench \-M prepared therefore reports the syntax error and then 'prepared statement "P\_0" does not
  exist' for its Bind\. goopg's analyzeAtParse ignored a parser failure, stored the statement, and failed only at
  Execute\.
- analyzeAtParse now returns the syntax error \(syntaxErrorMsg / syntaxErrorCode, with position and hint, as
  Execute does\) when the query begins like a query or DML \(SELECT, INSERT, UPDATE, DELETE, WITH, VALUES, TABLE,
  MERGE\)\. Statements goopg handles by string match before its grammar \(CREATE/DROP DATABASE and ROLE,
  compatibility no\-ops\) still go on to Execute\.

## 0004i7 — constraint index tablespace \(done 2026\-12\-19\)

- pgbench \-i \-\-index\-tablespace runs `alter table … add primary key (…) using index tablespace \"ts\"`\. gram\.y's
  OptConsTableSpace was missing, so goopg reported a syntax error at \"using\"\.
- grammar: `opt_cons_tablespace` \(empty, or USING INDEX TABLESPACE ColId\) after the column list and INCLUDE of the
  ALTER TABLE ADD PRIMARY KEY and UNIQUE constraints; the name lands in AlterTableAction\.IndexTablespace\.
- executor: execAlterTableAddPrimaryKey / execAlterTableAddUnique resolve it with resolveTablespaceClause before
  building the index \(42704 for an unknown tablespace, nothing built\) and pass the OID to createBTreeIndex in
  btreeIndexProps\.Tablespace, as CREATE INDEX … TABLESPACE does, so the CREATE INDEX WAL record carries it\. Setting
  catalog\.Index\.Tablespace after the build looked right until a restart, then read 0 \(probe and
  TestConstraintIndexTablespaceSurvivesRestart\)\.
- Result: regress tablespace 164→108; the four pgbench initialization assertions no longer stop at the ALTER\.
- Remaining: the CREATE TABLE forms and EXCLUDE \(M0150\-0101\)\.

## 0004i8 — keyword\-named PL/pgSQL variables \(done 2026\-12\-19\)

- pgbench 001's retry scripts declare `exists boolean` and use it next to the EXISTS sublink:
  `SELECT EXISTS (SELECT * FROM t) INTO STRICT exists; IF NOT exists THEN …`\.
- Declarations: pl\_gram\.y decl\_varname accepts any word that pl\_reserved\_kwlist\.h does not reserve\. goopg's SQL
  lexer marks SQL keywords as keyword tokens and leaves some PL/pgSQL\-reserved words \(STRICT, LOOP\) as identifiers,
  so isPLVarNameToken checks the word against the reserved list for both kinds; a quoted name is always accepted\.
- Statements: a keyword\-named variable followed by `=`, `:=` or `[` is an assignment and is checked before the
  statement keywords, as pl\_scanner\.c does for unreserved keywords \(`return := return + 1`\)\. SELECT INTO and
  EXECUTE INTO targets accept the same names\.
- Substitution: goopg puts variable values into SQL text before parsing it; PG only resolves variables at
  ColumnRef positions\. substitutePlpgsqlFrameVarsInSQL now leaves two non\-ColumnRef positions alone: a word
  followed by `(` \(a function call, or a construct such as EXISTS \(…\)\) and the statement's first word \(its command
  keyword, e\.g\. COMMENT ON\)\. Before this, `count(*)` with a variable named count, and `lower(lower)`, broke too\.
- Result: regress plpgsql 1223→1202 \(unreserved\_test and a `(43,foo)` composite case\); the pgbench DO blocks run\.
- Remaining: text substitution still differs from PG's ColumnRef hook in other positions \(see the ledger\); the
  retry case waits on pg\_locks advisory waiters \(i9\)\.

## 0004i9 — advisory lock waiters in pg\_locks \(done 2026\-12\-19\)

- pgbench 001's retry scripts loop on pg\_locks until the other client waits on an advisory lock \(granted = f\)\.
  goopg's advisory rows listed only holders, with pid 0, so the loop never ended\.
- advisoryManager\.PgLockRows now emits, as pg\_lock\_status does from each LOCK's holders and waitProcs, one
  granted row per holder and one granted = f row per waiter\. A waiter records its requested mode and key form\.
- pid: the server registers each connection's advisory identity \(the session registry advisory locks are keyed
  on\) with its backend pid \(RegisterAdvisorySessionPID\), so the rows join pg\_stat\_activity; unregistered
  identities \(unit tests\) still report 0\.
- Result: the serialization retry case runs to completion; its remaining assertions need i10 \(PGOPTIONS escapes\),
  and the deadlock case needs advisory deadlock detection \(i11\)\.

## 0004i10 — startup options split as pg\_split\_opts \(done 2026\-12\-19\)

- pgbench 001 sets PGOPTIONS to `-c default_transaction_isolation=repeatable\ read`\. postinit\.c pg\_split\_opts
  splits the startup \"options\" string on unescaped whitespace, and a backslash adds the next character literally\.
  goopg split on every space and kept the backslash, so the value became `repeatable\` and was dropped\.
- parsePGOptions now uses splitPGOpts, then reads the GUC switches as process\_postgres\_switches does: `-c
  name=value` \(attached or two words\) and `--name=value`, with ParseLongOption's '\-' → '\_' in the name\.
- Remaining: the other postgres switches \(\-B, \-d, \-e, \-F, …\) are still ignored; and the case still needs
  default\_transaction\_isolation to take effect \(i12\)\.

## 0004i11 — advisory lock deadlock detection \(done 2026\-12\-19\)

- pgbench 001 \"deadlock with retrying\" crosses two clients' advisory locks; PG fails one with 40P01 after
  deadlock\_timeout and pgbench retries it\. goopg's advisory manager waited forever\.
- advisoryManager\.waitingOn maps each blocked session to the key \(and mode\) it waits for\. acquire arms a
  deadlock\_timeout timer; when it fires, deadlockCycleLocked follows waiter → holder of the awaited key → the key
  that holder waits for, … \(deadlock\.c DeadLockCheck restricted to advisory locks\)\. A chain back to the waiter is
  a deadlock: the waiter leaves the queue and fails with 40P01, one DETAIL line per edge in DeadLockReport's form
  \(`Process N waits for ExclusiveLock on advisory lock [db,classid,objid,objsubid]; blocked by process M.`\) and
  HINT `See server log for query details.` As in ProcSleep the check runs once per wait\.
- Result: prove of 001\_pgbench\_with\_server\.pl completes, 466/469 \(the rest is i12\)\.
- Remaining: cycles that mix advisory waits with table, row or transaction lock waits are not seen, because
  those wait in the lmgr lock manager \(ledger\)\.

## 0004i12 — default\_transaction\_isolation \(done 2026\-12\-20\)

- xact\.c StartTransaction sets XactIsoLevel = DefaultXactIsoLevel for every transaction\. goopg began every
  transaction at READ COMMITTED, so pgbench 001's REPEATABLE READ retry case \(set through PGOPTIONS\) never saw
  the 40001 it retries on\.
- sessionDefaultIsolation reads the session's default\_transaction\_isolation; the simple and extended dispatch,
  COPY, a procedure's COMMIT chain and the post\-block re\-arm all begin at it\. BEGIN ISOLATION LEVEL still replaces
  the transaction when its level differs\.
- Snapshot timing: a transaction\-snapshot transaction takes its snapshot at its first statement that needs one,
  never at BEGIN, SET or SHOW \(pquery\.c PlannedStmtRequiresSnapshot\)\. statementSnapshot returns an unpinned
  fresh snapshot for such a statement while the RR/SSI snapshot is not yet pinned
  \(transam\.Manager\.HasTransactionSnapshot\), and pins otherwise\. stmtRequiresSnapshot is that function's
  exclusion list\.
- transaction\_isolation is bound to the running transaction \(guc\_tables\.c\): SHOW and current\_setting read it
  through liveXactSetting, and the simple\-query SHOW fast path routes it to the executor like
  transaction\_read\_only\. SHOW TRANSACTION ISOLATION LEVEL is gram\.y's alias\.
- Result: prove of 001\_pgbench\_with\_server\.pl passes 469/469; regress transactions 184→180\.

## 0004i — pgbench 001 faithful port \(done 2026\-12\-20\)

- With i1–i12 the upstream 001\_pgbench\_with\_server\.pl passes 469/469 under prove against goopg\. The port is a
  Go transcription, TestPort\_Pgbench001WithServer, under the stub's name\.
- pgbench\_001\_harness\_test\.go mirrors what the \.pl takes from PostgreSQL::Test::Cluster, ::Utils and Test::More:
  pgbench\(\) \(opts split on whitespace, script files under the node's basedir with the @weight suffix dropped,
  then command\_checks\_all: one status assertion and one like per stdout / stderr pattern\), safe\_psql / psql,
  append\_conf / reload, slurp\_file of the server log, check\_data\_state, check\_pgbench\_logs, and counted
  ok / is / like / unlike with todo\_start / todo\_end\.
- Patterns are kept in Perl syntax\. perlLike adds the three Perl semantics RE2 lacks and the \.pl relies on:
  \$ also matching before a final newline, a pattern that is only a negative lookahead matching every string, and
  a \\1 backreference to the first group \(the serialization case's stderr check uses its own exact matcher\)\.
- The \.pl's sections are pgbench001Part1\-6, each naming its line range; the driver checks that exactly 469
  assertions are reached\. The 3 inside the PROC\_IN\_VACUUM TODO block report but never fail, as in Test::More\.

## 0004j — pgbench 002 faithful port \(done 2026\-12\-20\)

- 002\_pgbench\_no\_server\.pl starts no server: it checks pgbench's option and script parsing \(208 assertions\)\.
  The old stub ran initdb and expected a connection failure\. prove of the upstream file passes 208/208 with the
  local PG 18\.3 pgbench, so there was no engine blocker\.
- TestPort\_Pgbench002NoServer reuses the pgbench\_001 harness with a nil node \(commandEnv then sets no
  PGHOST/PGPORT/PGUSER, as PostgreSQL::Test::Utils does\)\. The \.pl's pgbench\_scripts sub differs from
  Cluster\.pm's: it unlinks an existing file and passes the cleaned file name, and the port keeps that\.

## 0004k1 — initdb checks the generated postgresql\.conf \(done 2026\-12\-20\)

- initdb's bootstrap backend reads the postgresql\.conf initdb just wrote, so `--set foo=bar` \(unknown name\) or
  a value the parameter rejects fails initdb\. goopg has no bootstrap backend; initdb\.Init now does that read
  itself \(checkBootstrapConf: ParseConfigFile, then each entry against the default GUC registry\) before any
  catalog is written\. A dotted custom name is a placeholder and passes, as upstream\.
- Result: prove of initdb/t/001\_initdb\.pl passes 44/44 \(with\_icu=no\)\.
- Remaining: on failure goopg leaves the data directory; PG removes what it created unless \-\-no\-clean \(ledger\)\.

## 0004k — initdb 001 faithful port \(done 2026\-12\-20\)

- TestPort\_Initdb001 builds goopg into a temp bin directory with `initdb` and `postgres` symlinks and puts it
  first on PATH, ahead of the PG 18\.3 tools, so the \.pl's `initdb` runs goopg's initdb personality while
  pg\_controldata and pg\_checksums are PostgreSQL's\. Commands are looked up on the child's PATH and get the
  full path as argv\[0\], as IPC::Run does\.
- tap\_utils\_harness\_test\.go mirrors the PostgreSQL::Test::Utils helpers \(command\_ok, command\_fails,
  command\_fails\_like, command\_like, program\_help\_ok, program\_version\_ok, program\_options\_handling\_ok,
  check\_mode\_recursive, check\_pg\_config\) with the same assertion counts and names, and Utils\.pm's
  environment scrub \(LANGUAGE and the PG\* variables removed\), for the remaining ports\.
- with\_icu follows the build under test: goopg is a no\-ICU build, so the 44\-assertion branch runs; the ICU
  branch is M0150\-0105\.

## 0004l1 — no goopg\-private files under global/ \(done 2026\-12\-20\)

- PG's pg\_checksums \(and basebackup's checksum verification\) reads every regular file under global/,
  base/<db>/ and the tablespaces as relation pages, except pg\_control, pg\_filenode\.map, pg\_internal\.init\*
  and PG\_VERSION\. goopg kept three private flat files in global/ — system\_identifier, pg\_goopg\_features and
  timeline\_id — so pg\_checksums failed with \"could not read block 0\" on any goopg cluster\.
- They now live at the top of the data directory as goopg\_system\_identifier, goopg\_features and
  goopg\_timeline\_id\. Reads fall back to the old global/ paths, so a cluster created by an older goopg keeps its
  identity, capabilities and timeline; writes go to the new paths only, and the old files are left in place\.
- TestInitLeavesOnlyRelationFilesForPgChecksums pins the layout: after init, global/ and base/<db>/ hold only
  relation files and pg\_checksums' skip list\.
- Result: prove of pg\_checksums/t/002\_actions\.pl 37/66 → 65/66; the last is l2 \(data\_checksums from pg\_control\)\.

## 0004l2 — postgres \-C reads the runtime\-computed values from pg\_control \(done 2026\-12\-20\)

- PostmasterMain reads the control file before it answers \-C, so `postgres -C data_checksums` on an offline
  cluster reports pg\_control's data\_checksum\_version \(which pg\_checksums \-\-enable/\-\-disable rewrite\)\. goopg's
  \-C fell back to the GUC registry's boot value\.
- postgresSetting now builds the default registry, applies recordClusterStateGUCs \(the same setter the server
  runs at startup: data\_checksums and wal\_segment\_size from pg\_control\), and answers from it\.
- Result: prove of pg\_checksums/t/002\_actions\.pl 66/66\.

## 0004l — pg\_checksums 002 faithful port \(done 2026\-12\-20\)

- With l1 \(private files out of global/\) and l2 \(\-C from pg\_control\) the upstream 002\_actions\.pl passes
  66/66; TestPort\_PgChecksums002Actions transcribes it over a tapnode goopg node\.
- The bin directory first on PATH holds goopg as postgres and initdb and a copy of PG 18\.3's pg\_ctl: pg\_ctl
  resolves its own path through symlinks before looking for postgres next to itself, so a symlinked pg\_ctl
  would find PG's postgres instead of goopg\.
- tap\_utils\_harness\_test\.go gained Utils\.pm command\_checks\_all and append\_to\_file, with test names that
  print patterns as Perl prints a qr//\.

## 0004m1 — DROP OWNED BY \(done 2026\-12\-20\)

- scripts/t/020\_createdb\.pl runs `DROP OWNED BY role_foobar`; goopg had no DropOwnedStmt, the \.pl died after
  50 of its 52 assertions\.
- DropOwnedStmt is parsed in the hand DDL parser beside DROP ROLE\. execDropOwned is a bounded port of
  pg\_shdepend\.c shdepDropOwned for the current database: every role must exist; the bootstrap superuser is
  refused \(\"required by the database system\"\); the roles' tables are dropped together in one DROP TABLE with
  the statement's CASCADE/RESTRICT, as performMultipleDeletions treats them as one set; and the roles are
  removed from the policies of the remaining tables, a policy left with no role being dropped
  \(RemoveRoleFromObjectPolicy\)\.
- Remaining \(ledger\): other owned object kinds, privilege revocation, and shared objects\.

## 0004m2 — CREATE DATABASE locale\-provider checks \(done 2026\-12\-20\)

- goopg's CREATE DATABASE \(a string\-intercepted path in internal/postmaster/database\_ddl\.go\) ignored
  LOCALE\_PROVIDER, BUILTIN\_LOCALE, ICU\_LOCALE and ICU\_RULES, so createdb calls that PG refuses succeeded\.
- createdb\_locale\.go ports dbcommands\.c createdb's order: LOCALE\_PROVIDER is parsed with the options \(42P17
  \"unrecognized locale provider\"\); after STRATEGY the provider defaults to the template's and the locale to
  LOCALE, then BUILTIN\_LOCALE, then ICU\_LOCALE; the provider\-specific options need their provider; builtin
  needs a locale that builtin\_validate\_locale accepts for the encoding; icu fails as a \-\-without\-icu
  PostgreSQL does; and a template other than template0 must have the same provider\.
- Every goopg database is libc with no datlocale, so that is the template provider\. The new database's provider
  and locale are not stored yet \(ledger\)\.

## 0004m3a — pg\_describe\_object \(done 2026\-12\-20\)

- scripts/t/020\_createdb\.pl describes pg\_shdepend rows with pg\_describe\_object; pg\_proc listed it but goopg
  had no implementation\.
- describeObject ports objectaddress\.c getObjectDescription for relations \(the relkind word of
  getRelationDescription and the regclass rendering, schema\-qualified off the search\_path; \"column … of …\" for
  objsubid > 0\), roles, policies \(\"policy … on table …\"\), schemas and databases\. Any other class, or a
  missing object, returns NULL, as missing\_ok does\.

## 0004m3 — pg\_shdepend rows derived from the catalog \(done 2026\-12\-20\)

- scripts/t/020\_createdb\.pl test 28 reads pg\_shdepend in a database created from a template and expects the
  template's owner and policy dependencies there\. goopg's view returned no rows\.
- PostgreSQL keeps pg\_shdepend as a shared heap maintained by recordDependencyOnOwner, changeDependencyOnOwner,
  CreatePolicy and copyTemplateDependencies \(catalog/pg\_shdepend\.c\)\. goopg already stores the same facts on the
  catalog objects \(Table\.Owner, PolicyInfo\.Roles, the per\-database schema owners\), and a database created from a
  template gets them with its copied catalog\. So the view is now rendered from that state
  \(internal/catalog/shdepend\_rows\.go PGShdependRows\), as goopg already does for pg\_class, instead of keeping a
  second copy in sync\.
- Rows: 'o' for relations \(classid 1259\) and schemas \(2615\) whose owner is not pinned; 'r' for each policy role
  \(3256\) other than PUBLIC and pinned roles; dbid is the database oid; objsubid 0; refclassid pg\_authid\. A role
  below FirstUnpinnedObjectId \(the bootstrap superuser, the pg\_\* roles\) gets no row, as shdepAddDependency
  skips pinned roles\.
- The tablespace owner rows still go only to the pg\_shdepend heap for a PG standby \(sys\_pg\_shdepend\.go\); other
  dependent classes and ACL 'a' rows are not rendered \(deferral ledger\)\.

## 0004m4 — CREATE DATABASE checks LC\_COLLATE / LC\_CTYPE \(done 2026\-12\-20\)

- scripts/t/020\_createdb\.pl tests 34 and 37 pass a quoted injection attempt as \-\-lc\-collate / \-\-lc\-ctype and
  expect createdb's \"invalid LC\_COLLATE locale name\" \(or the template\-incompatibility error\)\. goopg accepted any
  name and only failed later with \"database already exists\"\.
- checkCreateDatabaseLocale \(internal/postmaster/createdb\_locale\.go\) now follows dbcommands\.c createdb after the
  strategy check: LOCALE sets both settings, LC\_COLLATE / LC\_CTYPE override it, an unset one is the template's;
  each must pass check\_locale \(misc\.LocaleAvailable, the glibc setlocale answer\) or fails 42809 with the builtin /
  ICU hint; check\_encoding\_locale\_matches compares a utf8 codeset with the database encoding; and from a template
  other than template0 both must equal the template's \(\"C\", as every goopg pg\_database row says\)\.
- The datcollate / datctype of the new database are still rendered as \"C\" \(deferral ledger\)\.

## 0004m5 — log\_statement lines in elog's stderr format \(done 2026\-12\-20\)

- scripts/t/020\_createdb\.pl tests 44 and 48 \(issues\_sql\_like\) match `statement: CREATE DATABASE foobar6s STRATEGY
  "WAL_LOG" TEMPLATE foobar2` in the server log\. goopg wrote the statement through its structured logger as
  `msg="statement: …"`, which escapes the double quotes, so the match failed\.
- logStatement \(internal/postmaster/statement\_log\.go\) now writes `<log_line_prefix>LOG:  statement: <query>` to the
  PG\-format server log \(Config\.ServerLog, stderr in every real server\) through logServerLogLine
  \(server\_log\.go\), and a LOG record for csvlog / jsonlog, as exec\_simple\_query's ereport\(LOG\) does\. The structured
  line remains only for servers built without a server log \(unit tests\)\. tapnode's log reader passes PG\-format lines
  through unchanged\.
- With this the upstream \.pl passes 52/52 against goopg\.
- The duration lines \(logDuration\) and the other LOG\-level reports still go through the structured logger
  \(deferral ledger\)\.

## 0004m — scripts 020\_createdb faithful port \(done 2026\-12\-20\)

- TestPort\_Scripts020Createdb \(internal/testport/scripts\_020\_createdb\_test\.go\) replaces the two\-call stub and
  transcribes scripts/t/020\_createdb\.pl in order: help/version/options checks, issues\_sql\_like \(ok of the exit
  code, then like over the server log written since the command started, via tapnode LogSize / LogFrom\), the
  builtin\-provider and invalid\-option cases, the shared\-dependency check through pg\_shdepend and
  pg\_describe\_object, quote handling, strategies, and DROP OWNED; 52 assertions with with\_icu=no\.
- Children that made it pass: m1 DROP OWNED, m2 locale\-provider checks, m3a pg\_describe\_object, m3 pg\_shdepend
  rows, m4 LC\_COLLATE / LC\_CTYPE checks, m5 log\_statement lines in elog format\.
- tapnode's goopg node does not write Cluster\.pm init's postgresql\.conf additions, so the port appends
  log\_line\_prefix and log\_statement itself\.

## 0004n1 — regclassin resolves pg\_toast names \(done 2026\-12\-20\)

- scripts/t/090\_reindexdb\.pl setup prints `reltoastrelid::regclass` and feeds the name back as
  `'pg_toast.pg_toast_N'::regclass`\. goopg keeps TOAST relations and their indexes as synthetic OIDs \(parent \+ 100M /
  \+ 200M\) outside the table and index maps: regclassout rendered them \(ToastRelName\) but regclassin failed 42P01\.
- regIdentifierInput's regclass arm now resolves a pg\_toast\-qualified name through LookupToastRel before the miss,
  scoped to the connection's database \(LookupToastRel gained the dbOid argument\)\. The \.pl then runs to its end:
  64/64 reached, 50 pass; the remaining blockers are filed as 0004n2–n5\.
- Catalog TOAST tables \(the seeded pg\_toast\_NNNN rows of system catalogs\) still do not resolve by name \(deferral
  ledger\)\.

## 0004n2a — catalog indexes in pg\_index; regclass for system relations \(done 2026\-12\-20\)

- scripts/t/090\_reindexdb\.pl snapshots pg\_constraint\_oid\_index and pg\_constraint's TOAST index through pg\_class
  joined with pg\_index and prints them with ::regclass; reindexdb \-\-jobs resolves
  `'information_schema.sql_features'::regclass`\. goopg's pg\_index listed only user indexes, and regclass could
  neither print nor read the names of catalog indexes, catalog TOAST relations or information\_schema relations
  \(none of them are in the table / index maps\)\.
- The seed generator \(scripts/gen\-pg\-catalog\-seed\-rows\.py\) now also captures seedPgIndexRows, the 163 pg\_index
  rows of a PG 18\.3 initdb, which PGIndexRowsForDBOid appends to every database's view\.
- internal/catalog/system\_rel\_names\.go indexes seedPgClassRows by OID and by schema\.name; regclassout,
  regclassin \(an unqualified name looks in pg\_catalog\) and pg\_table\_is\_visible fall back to it\.
- Relfilenode / OID changes on REINDEX remain open as 0004n2\.

## 0004n2b — REINDEX builds into a new relfilenode \(done 2026\-12\-20\)

- PG's reindex\_index calls RelationSetNewRelfilenumber: the rebuilt index gets a new file, numbered from the OID
  counter \(GetNewRelFileNumber\); the new file is removed if the transaction aborts and the old one once it commits;
  pg\_class\.relfilenode names the new one\. goopg rebuilt the index in place under the file named by its OID, and
  REINDEX DATABASE had no case at all\.
- catalog\.Index gained RelFileNodeOID \(zero = named by the OID\) and FileOID\(\); every index locator goes through it:
  IndexRelFileNode, IndexRealPages, the pg\_class virtual and heap rows \(catalogRelfilenodeForIndex\), the
  CREATE DATABASE template copy \(which keeps the template's relfilenode, as PG's file copy does\) and the restart
  reload from pg\_class \(which advances the OID counter past the number\)\.
- reindexOp\.rebuildIndex allocates the new number, builds into it with the existing bulk build, schedules the new
  file's removal at abort \(createdRelationStorage\) and the old file's at commit \(dropRelationStorage\), records a
  session undo of the field, and rewrites the pg\_class heap row\. reindexDatabase rebuilds every user table of the
  current database in OID order \(system catalogs skipped since PG 16; other sessions' temp tables skipped\)\.
- Still open: the TOAST index \(0004n2c\), CONCURRENTLY's new OIDs \(0004n2d\), REINDEX SYSTEM \(0004n2e\)\.

## 0004o — scripts/t/091\_reindexdb\_all\.pl faithful port \(done 2026\-12\-21\)

- prove of the upstream \.pl against goopg passes 13/13 with no engine change: reindexdb \-\-all with \-\-system,
  \-\-schema, \-\-index and \-\-table, the invalid database \(datconnlimit \-2\) skipped by \-\-all, and its FATAL on
  \-\-dbname\.
- TestPort\_Scripts091ReindexdbAll replaces the one\-call stub: the \.pl transcribed in order over the pgb001
  Cluster\.pm / Utils mirror, with issues\_sql\_like reading the server log since each command and PGOPTIONS set as
  the \.pl sets it\.
