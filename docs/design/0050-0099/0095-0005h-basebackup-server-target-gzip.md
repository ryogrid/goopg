# BASE\_BACKUP targets and server-side gzip (M0095-0005h)

Status: accepted (2026-12-23)

## Problem

`pg_basebackup --target server:<dir>` sends `BASE_BACKUP (TARGET 'server',
TARGET_DETAIL '<dir>')`. goopg ignored TARGET\_DETAIL and COMPRESSION and
always streamed the archives as CopyData `d` frames. The client, which in
that mode expects no payload, then failed with "unexpected payload data".
Server-side compression (`--compress server-gzip`) was accepted but did
nothing. pg\_verifybackup/t/008\_untar.pl died at its first backup (0/1).

## Design: PG's bbsink chain, ported stage by stage

PG's SendBaseBackup stacks these sinks, outermost first: progress →
compression → throttle → target → copystream. goopg's
`baseBackupStreamer` (`internal/backup/basebackup.go`) now runs the same
stages in the same order:

| PG sink | goopg |
|---|---|
| progress: `bytes_done` counts uncompressed bytes | `Write` counts `bytesDone` and sends a `p` frame every interval. |
| bbsink\_gzip (basebackup\_gzip.c) | `beginArchive` appends `.gz` to the archive name and opens a `gzip.Writer` at the spec level (Z\_DEFAULT\_COMPRESSION = -1). `endArchive` writes the gzip trailer. The manifest is not compressed. |
| bbsink\_throttle (MAX\_RATE) | `throttle` now meters `rawDone`, the byte count after compression. |
| bbsink\_server (basebackup\_server.c) | `<dir>/<archive>` is created with O\_EXCL, then fsynced and closed at `endArchive`. The manifest goes to `backup_manifest.tmp`, is fsynced, then renamed (`writeServerManifest`). |
| bbsink\_copystream (`send_to_client` only for TARGET client) | The `n` frames and the manifest's `m` frame are always sent. `d` payload is sent only for TARGET client. Each `endArchive` sends a `p` frame (end\_archive's progress report). |

Option handling ports parse\_basebackup\_options and basebackup\_target.c
(`basebackup_target.go`):

- TARGET\_DETAIL without TARGET is an error, and `client` and `blackhole`
  refuse a detail. `server` requires one; any other target is 0A000
  `unrecognized target`.
- COMPRESSION takes `none`, `gzip`, `lz4` or `zstd`; anything else is
  `unrecognized compression algorithm`. COMPRESSION\_DETAIL without
  COMPRESSION is an error.
- `parseCompressSpecification` ports parse\_compress\_specification and
  validate\_compress\_specification. It accepts a bare integer level or
  `level` / `workers` / `long` keywords, with PG's error texts. Like the
  PG 18.3 oracle build (libz, no lz4 or zstd), lz4 and zstd fail with
  "this build does not support compression with LZ4/ZSTD".

`newServerSink` ports bbsink\_server\_new's checks, all made before the
backup starts:

- `has_privs_of_role(GetUserId(), pg_write_server_files)`. The postmaster
  attaches this check to the replication context with
  `backup.WithHasPrivsOfRole`, using the session user.
- The path must be absolute.
- The directory must not exist (it is then created with a plain mkdir,
  0700) or must be empty.

## Verification

- The upstream 008\_untar.pl runs 18/18 under prove (6 checked, 12 lz4/zstd
  skips, as on the oracle build). `TestPort_PgVerifybackup008Untar` ports
  it, also 18/18; inventory row VB-008 is now port / yes.
- goopg and a scratch PG 18.3 give the same errors for: a relative path, a
  non-empty directory, an unknown target, lz4, gzip level 10, gzip with
  workers, and a REPLICATION role without pg\_write\_server\_files.
- Server-side gzip produces the same archive names on both, and
  pg\_verifybackup accepts them, for TARGET server, `-Ft` and plain format.
- Unit tests: `TestCompressSpecification` and
  `TestResolveTargetAndCompression`.
- No regressions: the verifybackup 001-010 and pg\_basebackup 010/011 ports
  pass.

## Not done

- lz4 and zstd server-side compression; this matches the oracle build.
- The gzip byte stream is not byte-identical to zlib's: Go's header OS byte
  differs and the deflate blocks differ. The decompressed content is
  identical.
