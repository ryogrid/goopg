# BASE\_BACKUP with external tablespaces (M0095-0005c)

Status: accepted (2026-12-23)

## Problem

`CREATE TABLESPACE ts1 LOCATION '/dir'` makes `pg_tblspc/<oid>` a symlink to
`/dir`. This follows tablespace.c create\_tablespace\_directories
(`storage.CreateTablespaceDirectories`, M0149-0003). BASE\_BACKUP knew only
in-place tablespaces, where `pg_tblspc/<oid>` is a directory, so two things
went wrong:

- `collectInPlaceTablespaces` skipped the symlink.
- `filepath.Walk` lstat'ed the link and queued it as a regular file. Reading
  it then failed with `tar: read …/pg_tblspc/16388: is a directory`.

As a result, `pg_basebackup` with any external tablespace failed.
pg\_verifybackup/t/003\_corruption.pl died at its first backup (0/2).

## Design (ports of PG 18.3)

| PG | goopg (`internal/backup/basebackup.go`) |
|---|---|
| xlog.c do\_pg\_backup\_start: scan of `pg_tblspc` | `collectInPlaceTablespaces` takes numeric entries only (first digit 1-9). A symlink gives `path` = link target, with `rpath` set when the target lies under PGDATA. A directory (in-place) gives `path` = `rpath` = `pg_tblspc/<oid>`. Any other file type is skipped. |
| tablespace\_map content | `buildTablespaceMap` writes one `<oid> <target>` line per symlink, escaping `\n`, `\r` and `\\` with a backslash. In-place tablespaces are not listed. |
| perform\_base\_backup: `TABLESPACE_MAP` (sendtblspcmapfile) | Option `TablespaceMap`. `tablespace_map` follows `backup_label` in base.tar and in the manifest. The contents of `pg_tblspc` are not shipped, but its directory entry is (sendDir's `!sendtblspclinks` skip). pg\_basebackup sends this option for `-Ft`. |
| sendDir: S\_ISLNK under `./pg_tblspc` | A tar symlink entry (type `2`, mode 0777) pointing at the link target (`writeTarSymlink`). |
| sendDir: skip\_this\_dir for `ti->rpath` | base.tar keeps the directory entry for any tablespace directory inside PGDATA, but the walker does not descend into it. |
| SendTablespaceList, bbsink 'n' frame | spclocation and the archive frame path carry `ti->path`, which is the absolute target for a link. pg\_basebackup `--tablespace-mapping` matches on it. |
| backup\_manifest.c with a valid spcoid | Manifest paths stay `pg_tblspc/<oid>/<version>/…`. |

## Verification

- The upstream 003\_corruption.pl runs 92/92 under prove.
  `TestPort_PgVerifybackup003Corruption` ports it, also 92/92; inventory row
  VB-003 is now port / yes.
- An `-Ft` backup with a tablespace was taken from goopg and from a scratch
  PG 18.3. Both give the same `tablespace_map` (`<oid> <dir>`), the same
  `pg_tblspc/` handling (directory entry only, no links) and the same
  `<oid>.tar` layout. pg\_verifybackup accepts both.
- Unit tests: `TestCollectTablespacesSymlinkAndInPlace` and
  `TestBaseBackupOptionsTablespaceMap`.
- No regressions: the other verifybackup ports, the pg\_basebackup 010/011
  ports and recovery 031/032/033 all pass.

## Not done

- The tablespace list's `size` column is always NULL. PG fills it under
  PROGRESS (sendTablespace with sizeonly).
- Symlinks outside `pg_tblspc`, such as a symlinked `pg_wal`, are not
  handled the way sendDir handles them.
- The prove recipe still needs the scratch registration of
  `restart_after_crash` and `log_replication_commands` (M0150-0098). The Go
  port does not write those lines.
