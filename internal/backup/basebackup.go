// Package backup implements the BASE_BACKUP wire-protocol command on the
// goopg primary (M0102-0002).
//
// It mirrors postgres/src/backend/backup/ — upstream's `basebackup.c` is
// reached from `walsender.c`'s command dispatcher and never calls back into
// replication/, so this package is a LEAF of internal/replication. Do not
// import internal/replication (nor internal/postmaster) from here: the
// dependency runs postmaster -> replication -> backup, and an import in the
// other direction is an immediate cycle. The two helpers this package used to
// borrow from walsender.go / replication_util.go — writeStreamingError and
// formatLSN — are
// therefore carried locally.
//
// Implements the upstream `pg_basebackup`-compatible replication
// command so a libpq client (PostgreSQL's pg_basebackup or any other
// BASE_BACKUP-speaking tool) can clone a goopg primary into a fresh
// data directory. Wire shape mirrors
// postgres/src/backend/backup/basebackup_copy.c's `bbsink_copystream`:
//
//	S → C  RowDescription("recptr", "tli")
//	S → C  DataRow(startLSN, startTLI)
//	S → C  CommandComplete("SELECT")
//	S → C  RowDescription("spcoid","spclocation","size")
//	S → C  DataRow(NULL, NULL, NULL)            -- single default tablespace
//	S → C  CommandComplete("SELECT")
//	S → C  CopyOutResponse(format=0, natts=0)
//	S → C  CopyData('n' archive-name "base.tar"\0 tablespace-path ""\0)
//	S → C  CopyData('d' <tar bytes>)+           -- many frames
//	S → C  CopyData('p' int8be bytes-done)*     -- progress reports
//	S → C  CopyDone
//	S → C  RowDescription("recptr","tli")
//	S → C  DataRow(stopLSN, stopTLI)
//	S → C  CommandComplete("SELECT")
//	S → C  ReadyForQuery
//
// The tar payload is a POSIX ustar archive containing every file
// under `<DataDir>` except the per-process state listed in
// `baseBackupExcluded`. A synthetic `backup_label` is prepended;
// `global/pg_control` is emitted last so a recovering standby sees a
// consistent control file (upstream invariant). Files matching
// `excludeFiles` and the contents of directories matching
// `excludeDirContents` are omitted; the excluded directories themselves
// are shipped as empty tar entries (upstream invariant). Tablespaces
// beyond the default are out of v0 scope — the tablespace list
// result-set always reports a single NULL/NULL row mirroring the
// upstream "default tablespace only" shape.
//
// Verification: `basebackup_wire_test.go` drives a server through BASE_BACKUP
// via the in-process protocol harness and asserts the tar parses cleanly with
// `archive/tar` and contains `backup_label` + `global/pg_control` + at least
// one base/<oid>/ file. End-to-end interop with upstream pg_basebackup is
// exercised by M0102-0006/0007 once the E2E harness lands.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// Config is the narrow slice of the postmaster's Config that BASE_BACKUP
// needs. postmaster builds one in New (server.go) and it is immutable for the
// life of the process, so the Handler is constructed once rather than per
// connection.
type Config struct {
	// DataDir is the cluster directory that gets tarred up. Empty means
	// BASE_BACKUP is unavailable (in-process protocol-only tests).
	DataDir string
	// WAL supplies the start/stop LSNs stamped into backup_label and the
	// two recptr result sets. nil leaves them zero.
	WAL *xlog.Writer
	// WALSegmentSize sizes the pg_wal segment names when INCLUDE_WAL is on.
	WALSegmentSize int64
	// Checkpointer forces the pre-backup checkpoint and supplies the REDO
	// location patched into the shipped pg_control. nil skips the
	// checkpoint, matching the v0 in-process default.
	Checkpointer executor.Checkpointer
	// IsStandby reports whether the server is in recovery: a backup taken
	// there writes no XLOG_BACKUP_END record (do_pg_backup_stop's
	// backup_stopped_in_recovery arm). nil means a primary.
	IsStandby func() bool
	// ReplayLSN is the end of the last record a standby has replayed.
	ReplayLSN func() uint64
}

// WriteQueryErrorFunc writes an ErrorResponse plus a trailing ReadyForQuery on
// w and returns the caller's "error already reported" sentinel — it must never
// return nil on success. postmaster wires (*Server).writeQueryError
// (internal/postmaster/query.go) here, which returns errQueryErrorSent; the
// dispatch loop then recognises that sentinel with errors.Is and stops without
// sending a duplicate ReadyForQuery. Passing the writer as a callback rather
// than exporting it keeps that sentinel, and the "postmaster.handleQuery"
// Routine field, byte-identical to what the pre-split code emitted.
type WriteQueryErrorFunc func(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error

// Handler serves the BASE_BACKUP replication command. It replaces the
// *postmaster.Server receiver these methods used to hang off; the receiver is
// still named s and the config field is still named cfg so the handler bodies
// read exactly as they did inside postmaster.
type Handler struct {
	cfg  Config
	werr WriteQueryErrorFunc
}

// NewHandler returns a Handler. werr must be non-nil in production; see
// writeQueryError for what a nil one degrades to.
func NewHandler(cfg Config, werr WriteQueryErrorFunc) *Handler {
	return &Handler{cfg: cfg, werr: werr}
}

// writeQueryError forwards to the postmaster-supplied writer. A nil writer
// MUST NOT yield a nil error: the dispatch loop reads nil as "handled
// cleanly, keep reading frames", so swallowing the failure here would leave
// the client waiting on a reply that never comes.
func (s *Handler) writeQueryError(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	if s.werr == nil {
		return fmt.Errorf("backup: no error writer configured: %s: %s", code, msg)
	}
	return s.werr(w, code, msg, extra...)
}

// writeStreamingError emits an ErrorResponse on a CopyBoth-mode connection.
// Upstream's walsender does the same: an error mid-stream goes via a regular
// error frame and the standby treats it as a terminal disconnect. Twin of
// internal/replication's method of the same name — duplicated, not imported,
// to keep this package a leaf (see the package doc).
func (s *Handler) writeStreamingError(w *libpq.FrameWriter, code errcodes.Code, msg string) error {
	return s.writeQueryError(w, code, msg)
}

// formatLSN renders an LSN in upstream's X/X hex form. Third copy in the tree
// (internal/replication and internal/initdb carry the others) — the
// alternative is an import edge that would make this package non-leaf.
func formatLSN(lsn uint64) string {
	return fmt.Sprintf("%X/%X", uint32(lsn>>32), uint32(lsn))
}

// oidText is pg_type.dat's text OID, used for the recptr / spclocation
// result-set columns. Mirrors internal/postmaster/query.go's const block and
// catalog.OIDText; kept local so this package pulls in no extra dependency for
// two integers.
const oidText = 25

// oidInt8 is pg_type.dat int8 OID; used for the BASE_BACKUP result
// sets that report start/stop TLI. Mirrors upstream's
// `TupleDescInitBuiltinEntry(..., INT8OID, ...)` call at
// postgres/src/backend/backup/basebackup_copy.c:358.
const oidInt8 = 20

// baseBackupArchive is the single archive name emitted in the
// CopyData 'n' frame. Upstream pg_basebackup parses this verbatim
// (postgres/src/bin/pg_basebackup/pg_basebackup.c:`GetBackupArchive`).
const baseBackupArchive = "base.tar"

// baseBackupChunkBytes caps the size of each CopyData 'd' payload.
// Upstream uses a 64 KiB buffer (`bbsink_copystream`'s
// `bbs_buffer_length`); matching that keeps client-side memory
// behavior predictable.
const baseBackupChunkBytes = 64 * 1024

// baseBackupProgressInterval matches upstream's
// PROGRESS_REPORT_BYTE_INTERVAL (1 MiB) — emit a 'p' frame every
// 1 MiB of tar bytes shipped.
const baseBackupProgressInterval = 1 << 20

// excludeFiles lists filenames (base name only) that are never streamed in
// a BASE_BACKUP. When prefix is true the name is a prefix (e.g.
// "pg_internal.init" matches "pg_internal.init", "pg_internal.init.1", …).
// Mirrors upstream's excludeFiles[] in
// postgres/src/backend/backup/basebackup.c:191-225.
var excludeFiles = []struct {
	name   string
	prefix bool
}{
	{"postmaster.pid", false},
	{"postmaster.opts", false},
	{".goopg.ctl.sock", false}, // goopg-specific runtime socket
	{"postgresql.auto.conf.tmp", false},
	{"current_logfiles.tmp", false},
	{"backup_label", false},
	{"tablespace_map", false},
	{"backup_manifest", false},
	{"pg_internal.init", true}, // relcache init file — standby rebuilds on first access
	// M0106-0010 batched-44: drop the legacy goopg "global/pg_xact" flat
	// file (1-byte-per-XID) from the basebackup payload. PG standby reads
	// commit status from the PG-canonical "pg_xact/" SLRU directory at the
	// data-dir root, which IS shipped. The directory check above uses
	// IsDir() before this list, so the top-level "pg_xact" directory is
	// unaffected — this entry only matches the regular file in global/.
	{"pg_xact", false},
}

// excludeDirContents lists directory base names whose contents are never
// streamed. The directory entry itself IS shipped as an empty tar directory
// so a standby's startup code can stat the path without error.
// Mirrors upstream's excludeDirContents[] in basebackup.c:151-186.
var excludeDirContents = map[string]struct{}{
	"pg_replslot":  {}, // slot files are primary-owned; standby rebuilds them
	"pg_stat_tmp":  {}, // per-process stats; recreated on standby start
	"pg_dynshmem":  {}, // cleared by dsm_cleanup_for_mmap
	"pg_notify":    {}, // cleared by AsyncShmemInit
	"pg_serial":    {}, // not required for replay
	"pg_snapshots": {}, // cleared by DeleteAllExportedSnapshotFiles
	"pg_subtrans":  {}, // zeroed by StartupSUBTRANS
}

// isExcludedFile reports whether the file with the given base name should be
// omitted from the backup tar stream.
func isExcludedFile(base string) bool {
	for _, e := range excludeFiles {
		if e.prefix {
			if strings.HasPrefix(base, e.name) {
				return true
			}
		} else if base == e.name {
			return true
		}
	}
	return false
}

// ReplyBaseBackup is the top-level handler, invoked from
// internal/replication's HandleCommand (upstream: walsender.c's
// exec_replication_command reaching basebackup.c's SendBaseBackup). `args` is
// the suffix after `BASE_BACKUP ` (possibly empty for a bare `BASE_BACKUP`
// command, which upstream also accepts).
//
// pid is the walsender's backend pid: the backup's pg_stat_progress_basebackup
// row is keyed by it. ctx is the statement's context, so a CancelRequest
// (pg_cancel_backend) ends the backup with "canceling statement due to user
// request" and the session stays usable (M0149-0077l).
func (s *Handler) ReplyBaseBackup(ctx context.Context, w *libpq.FrameWriter, args string, pid int32) error {
	if s.cfg.DataDir == "" {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"BASE_BACKUP requires Config.DataDir to be set")
	}
	opts, err := parseBaseBackupOptions(args)
	if err != nil {
		return s.writeQueryError(w, errcodes.SyntaxError, err.Error())
	}
	if _, ok := parseManifestChecksumKind(opts.ManifestChecksums); !ok {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			fmt.Sprintf("BASE_BACKUP: unsupported manifest checksum type %q", opts.ManifestChecksums))
	}
	if opts.MaxRateSet && (opts.MaxRate < maxRateLower || opts.MaxRate > maxRateUpper) {
		return s.writeQueryError(w, errcodes.NumericValueOutOfRange,
			fmt.Sprintf("%d is outside the valid range for parameter \"%s\" (%d .. %d)",
				opts.MaxRate, "MAX_RATE", maxRateLower, maxRateUpper))
	}

	// The end of parse_basebackup_options (target, compression), then the
	// target sink's own checks (bbsink_server_new) — all before the backup
	// starts. M0095-0005h.
	sendToClient, serverDir, compSpec, bbErr := resolveTargetAndCompression(opts)
	if bbErr == nil && serverDir != "" {
		bbErr = newServerSink(ctx, serverDir)
	}
	if bbErr != nil {
		var extra []libpq.ErrorField
		if bbErr.detail != "" {
			extra = append(extra, libpq.ErrorField{Code: 'D', Value: bbErr.detail})
		}
		return s.writeQueryError(w, bbErr.code, bbErr.msg, extra...)
	}

	// pgstat_progress_start_command(PROGRESS_COMMAND_BASEBACKUP): the row
	// lives until the command ends, however it ends.
	progress := activity.StartBaseBackupProgress(pid)
	defer progress.End()
	progress.SetPhase(activity.BaseBackupPhaseWaitCheckpoint)

	// Force a synchronous IMMEDIATE checkpoint so the start-LSN we
	// report names a record whose redo image is on disk. Upstream's
	// `do_pg_backup_start` does the same: a non-spread checkpoint is
	// mandatory before sampling startptr.
	if s.cfg.Checkpointer != nil {
		if err := s.cfg.Checkpointer.CheckpointNow(); err != nil {
			return s.writeQueryError(w, errcodes.InternalError,
				fmt.Sprintf("BASE_BACKUP: checkpoint: %v", err))
		}
	}

	// Fetch the checkpoint REDO LSN. This is the point from which WAL
	// replay must begin for a consistent backup — pg_basebackup uses
	// it as the START_REPLICATION start position. Fall back to
	// WrittenLSN() if the checkpointer hasn't recorded a REDO yet
	// (e.g. no prior checkpoint).
	// goopg uses 1-based LSNs internally; PG expects 0-based in
	// pg_control and backup_label — subtract 1 for those artefacts.
	redoLSN := uint64(0)
	ckptRecLSN := uint64(0)
	if s.cfg.Checkpointer != nil {
		redoLSN = s.cfg.Checkpointer.CheckpointRedoLSN()
		// A9-checkpoint-opcode: the checkpoint RECORD no longer sits at the
		// redo point (an ONLINE checkpoint's record is preceded by
		// XLOG_RUNNING_XACTS), so backup_label's CHECKPOINT LOCATION and
		// pg_control's CheckPoint must name the record's own start — a PG
		// standby reads the record AT that LSN and rejects anything that
		// is not an RM_XLOG checkpoint.
		ckptRecLSN = s.cfg.Checkpointer.LastCheckpointRecordLSN()
	}
	// No checkpoint or restartpoint has completed in this process — a
	// standby that has not adopted a restartpoint yet. do_pg_backup_start
	// then starts at pg_control's checkpoint (ControlFile->checkPoint /
	// checkPointCopy.redo, the base backup's own checkpoint on a fresh
	// standby), whose WAL the node still keeps. Falling back to the end of
	// WAL started the backup where no WAL exists yet: pg_basebackup -X
	// stream received nothing and the label named a redo point that was
	// never written, so a cascading standby built from it could not start
	// (M0149-0077f). pg_control stores PG byte LSNs; these are 1-based.
	if redoLSN == 0 && s.cfg.DataDir != "" {
		if cd, err := control.ReadControlFile(s.cfg.DataDir); err == nil && cd != nil && cd.CheckPointCopyRedo != 0 {
			redoLSN = cd.CheckPointCopyRedo + 1
			if cd.CheckPoint != 0 {
				ckptRecLSN = cd.CheckPoint + 1
			}
		}
	}
	if redoLSN == 0 && s.cfg.WAL != nil {
		redoLSN = s.cfg.WAL.WrittenLSN()
	}
	if ckptRecLSN == 0 {
		ckptRecLSN = redoLSN
	}

	// startLSN is the WAL-range bookend pg_basebackup sends back as
	// the START_REPLICATION position. Must be the checkpoint REDO
	// LSN (not WrittenLSN) so the WAL sender streams from the
	// consistency point, covering every record between the checkpoint
	// and the backup end. M0105-0007.
	startLSN := redoLSN

	// M0102-0007: after the forced checkpoint, build a pg_control image
	// carrying the checkpoint REDO location so the resulting backup's
	// global/pg_control carries a valid checkpoint — PostgreSQL
	// standbys reject pg_control with a zero redo point.
	// M0131-S29: the image goes into the TAR ONLY. This used to rewrite the
	// live cluster's pg_control (minRecoveryPoint=1, backupEndPoint=redo),
	// which upstream never does (basebackup.c:352-360 sends the control file
	// through a plain sendFile) and which makes a promoted (TLI >= 2) primary
	// FATAL "requested timeline %u does not contain minimum recovery point"
	// (xlogrecovery.c:878-886) if it crashes before the next checkpoint
	// rewrites the field.
	// M0131-S18.3: the timeline is resolved BEFORE the pg_control patch so
	// the checkPointCopy TLI matches the one the backup's segment names
	// and the START_TIMELINE reply carry. It used to be hardcoded to 1,
	// which only happened to be right on a never-promoted cluster.
	startTLI, err := initdb.LoadOrCreateTimelineID(s.cfg.DataDir)
	if err != nil {
		return s.writeQueryError(w, errcodes.InternalError,
			fmt.Sprintf("BASE_BACKUP: timeline: %v", err))
	}
	baseLSN0 := uint64(0)
	ckptLSN0 := uint64(0)
	// pgControlImage is the patched image shipped in place of the on-disk
	// file; nil means "ship the file verbatim" (no checkpoint to record, or
	// the control file could not be read — the pre-S29 code ignored that
	// error too, and a backup with an unpatched control file is still better
	// than a failed one).
	// On a standby it is made when the other files are sent: its minimum
	// recovery point is the end of the backup (do_pg_backup_stop).
	standby := s.cfg.IsStandby != nil && s.cfg.IsStandby()
	pgControlImage := func() []byte { return nil }
	if redoLSN > 0 {
		baseLSN0 = redoLSN - 1
		ckptLSN0 = ckptRecLSN - 1
		pgControlImage = func() []byte {
			replayed := uint64(0)
			if standby && s.cfg.ReplayLSN != nil {
				replayed = max(s.cfg.ReplayLSN(), 1)
			}
			image, _ := initdb.BackupControlImage(s.cfg.DataDir, redoLSN, ckptRecLSN, startTLI, replayed)
			return image
		}
	}

	// --- result-set 1: start LSN + TLI ---
	if err := writeRecPtrResult(w, startLSN, startTLI); err != nil {
		return err
	}

	// Enumerate in-place tablespaces (pg_tblspc/<oid>) up front: the list
	// drives both result-set 2 (one row per tablespace) and the per-tablespace
	// <oid>.tar archives streamed after base.tar.
	tblspcs, err := collectInPlaceTablespaces(s.cfg.DataDir)
	if err != nil {
		return s.writeQueryError(w, errcodes.InternalError,
			fmt.Sprintf("BASE_BACKUP: tablespaces: %v", err))
	}

	// sendDir's WARNINGs (a skipped special file) reach the client as
	// notices, from the size estimate and from the archive alike.
	warn := func(msg string) {
		_ = w.WriteNoticeResponse([]libpq.ErrorField{
			{Code: libpq.FieldSeverity, Value: "WARNING"},
			{Code: libpq.FieldSeverityNonLocal, Value: "WARNING"},
			{Code: libpq.FieldSQLState, Value: string(errcodes.Warning)},
			{Code: libpq.FieldMessage, Value: msg},
		})
	}

	// With PROGRESS, perform_base_backup first estimates each archive's
	// size (sendDir / sendTablespace with sizeonly): the tablespace list
	// carries it in kB and backup_total the sum. M0150-0117.
	sizes := make([]int64, len(tblspcs)+1) // the default tablespace last
	for i := range sizes {
		sizes[i] = -1
	}
	if opts.Progress {
		progress.SetPhase(activity.BaseBackupPhaseEstimateBackupSize)
		var total int64
		for i, ts := range tblspcs {
			n, err := tablespaceSize(ts)
			if err != nil {
				return s.writeQueryError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: tablespace size: %v", err))
			}
			sizes[i] = n
			total += n
		}
		entries, _, err := collectBaseEntries(s.cfg.DataDir, baseSkipRpath(tblspcs), opts.TablespaceMap, warn)
		if err != nil {
			return s.writeQueryError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: backup size: %v", err))
		}
		sizes[len(tblspcs)] = baseEntriesSize(entries)
		total += sizes[len(tblspcs)]
		progress.SetBackupTotal(total)
	}

	// --- result-set 2: tablespace list (default NULL row + one per tablespace) ---
	if err := writeTablespaceList(w, tblspcs, sizes); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("SELECT"); err != nil {
		return err
	}

	// --- CopyOutResponse: open the archive stream ---
	if err := w.WriteCopyOutResponse(0, nil); err != nil {
		return err
	}

	// --- stream tar bytes through CopyData 'd' frames (TARGET 'client'),
	// into files (TARGET 'server') or nowhere (TARGET 'blackhole') ---
	segSize := s.cfg.WALSegmentSize
	if segSize <= 0 {
		segSize = xlog.WALSegmentSize()
	}
	streamer := &baseBackupStreamer{
		w:                w,
		bytesDone:        0,
		nextProgressMark: baseBackupProgressInterval,
		ctx:              ctx,
		progress:         progress,
		maxRateBytes:     opts.MaxRate * 1024,
		start:            time.Now(),
		sendToClient:     sendToClient,
		serverDir:        serverDir,
		compression:      compSpec,
	}
	defer streamer.abort()
	if err := streamer.beginArchive(baseBackupArchive, ""); err != nil {
		return s.writeStreamingError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: %v", err))
	}
	progress.SetTablespacesTotal(int64(len(tblspcs) + 1))
	progress.SetPhase(activity.BaseBackupPhaseStreamBackup)
	wantManifest := opts.Manifest == "yes" || opts.Manifest == "force-encode"
	mck, _ := parseManifestChecksumKind(opts.ManifestChecksums) // validated at entry

	// -X fetch (BASE_BACKUP WAL): compute the inclusive [start,end] WAL
	// segment range to append to the tar. Mirrors basebackup.c:439-442
	// — XLByteToSeg(startptr) .. XLByteToPrevSeg(endptr). startptr is the
	// 0-based redo point (baseLSN0); endptr is the 0-based stop LSN sampled
	// now (emitBaseBackupTar reads files but writes no WAL, so WrittenLSN
	// is stable across the call).
	//
	// do_pg_backup_stop runs after the data files are sent and before the
	// WAL is (perform_base_backup), so the stop — XLOG_BACKUP_END on a
	// primary — is inside the fetched range: stopBackup is called once the
	// files are in the tar, and again (a no-op) before the result sets.
	// M0149-0023d.
	var stopLSN uint64
	stopped := false
	stopBackup := func() (uint64, error) {
		if stopped {
			return stopLSN, nil
		}
		stopped = true
		stopLSN = startLSN
		if s.cfg.WAL != nil {
			stopLSN = s.cfg.WAL.WrittenLSN()
		}
		if s.cfg.WAL != nil && redoLSN > 0 && (s.cfg.IsStandby == nil || !s.cfg.IsStandby()) {
			end, err := s.writeBackupEnd(baseLSN0, ckptLSN0, startTLI, segSize, opts.Label)
			if err != nil {
				return 0, err
			}
			stopLSN = end
		}
		return stopLSN, nil
	}
	walStartSeg := baseLSN0 / uint64(segSize)
	walEnd := func() (uint64, error) {
		end, err := stopBackup()
		if err != nil {
			return 0, err
		}
		endLSN0 := baseLSN0
		if end > 0 {
			endLSN0 = end - 1
		}
		walEndSeg := walStartSeg
		if endLSN0 != 0 {
			walEndSeg = (endLSN0 - 1) / uint64(segSize)
		}
		return max(walEndSeg, walStartSeg), nil
	}

	entries, err := emitBaseBackupTar(ctx, streamer, s.cfg.DataDir, opts.Label, baseLSN0, ckptLSN0, startTLI, segSize, standby, mck, opts.IncludeWAL, walStartSeg, walEnd, pgControlImage, tblspcs, opts.TablespaceMap, warn)
	if err != nil {
		if ctx.Err() != nil {
			return s.writeStreamingError(w, errcodes.QueryCanceled, "canceling statement due to user request")
		}
		return s.writeStreamingError(w, errcodes.InternalError,
			fmt.Sprintf("BASE_BACKUP: tar: %v", err))
	}
	if err := streamer.endArchive(); err != nil {
		return s.writeStreamingError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: %v", err))
	}
	progress.TablespaceDone()

	// --- per-tablespace archives: one <oid>.tar per in-place tablespace,
	// streamed after base.tar. Each begins with its own 'n' (new-archive)
	// frame naming "<oid>.tar" with the PGDATA-relative spclocation, followed
	// by the tablespace's version-dir tar bytes. Manifest entries accumulate
	// into the same list so the backup manifest covers tablespace files.
	for _, ts := range tblspcs {
		if err := streamer.beginArchive(strconv.FormatUint(uint64(ts.oid), 10)+".tar", ts.path); err != nil {
			return s.writeStreamingError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: %v", err))
		}
		tsEntries, err := emitTablespaceTar(ctx, streamer, ts, mck)
		if err != nil {
			if ctx.Err() != nil {
				return s.writeStreamingError(w, errcodes.QueryCanceled, "canceling statement due to user request")
			}
			return s.writeStreamingError(w, errcodes.InternalError,
				fmt.Sprintf("BASE_BACKUP: tablespace %d: %v", ts.oid, err))
		}
		entries = append(entries, tsEntries...)
		if err := streamer.endArchive(); err != nil {
			return s.writeStreamingError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: %v", err))
		}
		progress.TablespaceDone()
	}
	// do_pg_backup_stop: PROGRESS_BASEBACKUP_PHASE_WAIT_WAL_ARCHIVE, then
	// TRANSFER_WAL while the WAL range is handed over.
	progress.SetPhase(activity.BaseBackupPhaseWaitWALArchive)

	// Final progress report at end-of-archive (upstream parity).
	if err := writeProgressFrame(w, streamer.bytesDone); err != nil {
		return err
	}

	// --- backup manifest (before CopyDone, matching upstream's
	// SendBackupManifest → bbsink_copystream_begin_manifest sequence).
	// The 'm' frame announces the manifest; its bytes then flow through
	// the same CopyData 'd' framing as the tar. stopLSN is the WAL-range
	// end the manifest records, so compute it before building.
	// do_pg_backup_stop on a primary: XLOG_BACKUP_END with the backup's
	// start point — a restored node is consistent once it replays it
	// (backupEndRequired, from the label's "BACKUP METHOD: streamed") —
	// whose end is the stop point. Already done when the WAL was fetched.
	if _, err := stopBackup(); err != nil {
		return s.writeStreamingError(w, errcodes.InternalError, fmt.Sprintf("BASE_BACKUP: %v", err))
	}
	if wantManifest {
		sysID, err := initdb.LoadOrCreateSystemID(s.cfg.DataDir)
		if err != nil {
			return s.writeStreamingError(w, errcodes.InternalError,
				fmt.Sprintf("BASE_BACKUP: manifest system id: %v", err))
		}
		stopLSN0 := stopLSN
		if stopLSN0 > 0 {
			stopLSN0--
		}
		manifestBytes := buildBackupManifest(entries, sysID, startTLI, baseLSN0, stopLSN0, opts.Manifest == "force-encode")
		if serverDir != "" {
			// The copystream sink still announces the manifest; the server
			// sink writes it (send_to_client is false, so no payload).
			if err := w.WriteCopyData([]byte{'m'}); err != nil {
				return err
			}
			if err := writeServerManifest(serverDir, manifestBytes); err != nil {
				return s.writeStreamingError(w, errcodes.InternalError,
					fmt.Sprintf("BASE_BACKUP: manifest: %v", err))
			}
		} else if !sendToClient {
			if err := w.WriteCopyData([]byte{'m'}); err != nil {
				return err
			}
		} else if err := streamBackupManifest(w, manifestBytes); err != nil {
			return s.writeStreamingError(w, errcodes.InternalError,
				fmt.Sprintf("BASE_BACKUP: manifest: %v", err))
		}
	}

	if err := w.WriteCopyDone(); err != nil {
		return err
	}

	if err := writeRecPtrResult(w, stopLSN, startTLI); err != nil {
		return err
	}
	// EndReplicationCommand parity: upstream walsender wraps every
	// replication verb with a trailing `CommandComplete(<tag>)` via
	// `EndReplicationCommand` (postgres/src/backend/tcop/dest.c). For
	// BASE_BACKUP pg_basebackup reads this frame at line 2199 of
	// pg_basebackup.c and asserts PGRES_COMMAND_OK; omitting it
	// surfaces as "final receive failed: " (empty error) once the
	// stop-LSN row has been parsed because libpq returns NULL on the
	// next PQgetResult.
	if err := w.WriteCommandComplete("BASE_BACKUP"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// writeRecPtrResult emits the (recptr text, tli int8) one-row
// result-set used for both start and stop xlog locations. Mirrors
// `SendXlogRecPtrResult` in basebackup_copy.c.
func writeRecPtrResult(w *libpq.FrameWriter, lsn uint64, tli uint32) error {
	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "recptr", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "tli", TypeOID: oidInt8, TypeSize: 8, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	row := [][]byte{
		[]byte(formatLSN(lsn)),
		[]byte(strconv.FormatUint(uint64(tli), 10)),
	}
	if err := w.WriteDataRow(row); err != nil {
		return err
	}
	return w.WriteCommandComplete("SELECT")
}

// writeTablespaceList emits the (spcoid oid, spclocation text, size
// int8) result with a single all-NULL row. The NULL/NULL/NULL shape
// signals "default tablespace only" — upstream's `SendTablespaceList`
// also emits a single row for the default tablespace where spcoid /
// spclocation are NULL.
//
// Note: this does NOT terminate with CommandComplete — caller
// follows with one shared CommandComplete("SELECT") to match
// upstream's `bbsink_copystream_begin_backup` framing.
// sizes holds each archive's estimated size in bytes, the default
// tablespace last; -1 (no PROGRESS) is sent as NULL, else the size in kB
// (SendTablespaceList).
func writeTablespaceList(w *libpq.FrameWriter, tblspcs []inPlaceTablespace, sizes []int64) error {
	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "spcoid", TypeOID: 26 /* oid */, TypeSize: 4, TypeModifier: -1, Format: 0},
		{Name: "spclocation", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "size", TypeOID: oidInt8, TypeSize: 8, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	// One row per non-default tablespace, then the default tablespace's
	// NULL/NULL/NULL row last — matching the order BASE_BACKUP streams the
	// archives (tablespaces first, base.tar last) in upstream. goopg streams
	// base.tar first, but the tablespace-list ordering is informational for
	// tar-format clients, so we keep the upstream row order for parity.
	kB := func(i int) []byte {
		if i >= len(sizes) || sizes[i] < 0 {
			return nil
		}
		return []byte(strconv.FormatInt(sizes[i]/1024, 10))
	}
	for i, ts := range tblspcs {
		oid := []byte(strconv.FormatUint(uint64(ts.oid), 10))
		loc := []byte(ts.path)
		if err := w.WriteDataRow([][]byte{oid, loc, kB(i)}); err != nil {
			return err
		}
	}
	return w.WriteDataRow([][]byte{nil, nil, kB(len(tblspcs))})
}

// newArchiveFrame emits the CopyData 'n' header that names the
// upcoming archive. `path` is the absolute tablespace path; for the
// default tablespace this is empty (matching upstream's
// `ti->path == NULL ? "" : ti->path` choice).
func newArchiveFrame(w *libpq.FrameWriter, name, path string) error {
	buf := make([]byte, 0, 2+len(name)+len(path))
	buf = append(buf, 'n')
	buf = append(buf, []byte(name)...)
	buf = append(buf, 0)
	buf = append(buf, []byte(path)...)
	buf = append(buf, 0)
	return w.WriteCopyData(buf)
}

// writeProgressFrame emits the CopyData 'p' progress report.
// Payload is `'p' <int8 big-endian bytes-done>`.
func writeProgressFrame(w *libpq.FrameWriter, bytesDone uint64) error {
	var buf [9]byte
	buf[0] = 'p'
	binary.BigEndian.PutUint64(buf[1:], bytesDone)
	return w.WriteCopyData(buf[:])
}

// baseBackupStreamer adapts CopyData 'd' frame writing to an
// io.Writer interface so `archive/tar` can stream directly. It
// chunks writes to baseBackupChunkBytes and emits periodic 'p'
// progress reports — mirroring `bbsink_copystream_archive_contents`.
type baseBackupStreamer struct {
	w                *libpq.FrameWriter
	bytesDone        uint64
	nextProgressMark uint64
	ctx              context.Context
	// progress receives the streamed byte count (backup_streamed).
	progress *activity.BaseBackupProgress
	// maxRateBytes is MAX_RATE in bytes per second (0 = unthrottled); the
	// streamer sleeps so the average since start stays at or below it, as
	// bbsink_throttle does, and wakes early on cancel.
	maxRateBytes int64
	start        time.Time
	// chunkBuf backs the CopyData payload. review/260831 NB-19: a fresh
	// baseBackupChunkBytes buffer was allocated per chunk — one per 64 KiB of
	// backup — even though WriteCopyData writes the bytes out synchronously
	// and keeps nothing.
	chunkBuf []byte

	// sendToClient is bbsink_copystream's send_to_client: archive and
	// manifest bytes go out as CopyData 'd' only for TARGET 'client'.
	sendToClient bool
	// serverDir is TARGET 'server''s directory ("" otherwise); file is the
	// archive being written there (bbsink_server).
	serverDir string
	file      *os.File
	// compression is the server-side compression (bbsink_gzip); gz the
	// current archive's compressor.
	compression compressionSpec
	gz          *gzip.Writer
	// rawDone counts the bytes below compression — what MAX_RATE throttles
	// (bbsink_throttle sits under the compression sink).
	rawDone uint64
}

// beginArchive is bbsink_begin_archive down the chain: gzip names the
// archive "<name>.gz", the copystream sink announces it with a CopyData 'n'
// frame (always, whatever the target), and the server sink creates
// "<dir>/<name>" with O_EXCL.
func (s *baseBackupStreamer) beginArchive(name, path string) error {
	if s.compression.gzip() {
		name += ".gz"
	}
	if s.serverDir != "" {
		filename := filepath.Join(s.serverDir, name)
		f, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("could not create file \"%s\": %w", filename, err)
		}
		s.file = f
	}
	if s.compression.gzip() {
		gz, err := gzip.NewWriterLevel(rawArchiveWriter{s}, s.compression.level)
		if err != nil {
			return err
		}
		s.gz = gz
	}
	return newArchiveFrame(s.w, name, path)
}

// endArchive is bbsink_end_archive: gzip flushes its trailer, the server
// sink fsyncs and closes the file, and the copystream sink sends a progress
// report.
func (s *baseBackupStreamer) endArchive() error {
	if s.gz != nil {
		err := s.gz.Close()
		s.gz = nil
		if err != nil {
			return err
		}
	}
	if s.file != nil {
		f := s.file
		s.file = nil
		if err := file.Sync(f); err != nil {
			f.Close()
			return fmt.Errorf("could not fsync file \"%s\": %w", f.Name(), err)
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return writeProgressFrame(s.w, s.bytesDone)
}

// abort closes an archive file left open by an error.
func (s *baseBackupStreamer) abort() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
}

// writeRaw is the stage below compression: the throttle, the server sink's
// file and the copystream sink's 'd' frames.
func (s *baseBackupStreamer) writeRaw(p []byte) error {
	if s.file != nil {
		if _, err := s.file.Write(p); err != nil {
			return fmt.Errorf("could not write file \"%s\": %w", s.file.Name(), err)
		}
	}
	for len(p) > 0 {
		n := len(p)
		if n > baseBackupChunkBytes {
			n = baseBackupChunkBytes
		}
		if s.sendToClient {
			// Build the CopyData payload: 'd' type byte + chunk.
			if cap(s.chunkBuf) < 1+n {
				s.chunkBuf = make([]byte, 1+n)
			}
			buf := s.chunkBuf[:1+n]
			buf[0] = 'd'
			copy(buf[1:], p[:n])
			if err := s.w.WriteCopyData(buf); err != nil {
				return err
			}
		}
		s.rawDone += uint64(n)
		p = p[n:]
		if err := s.throttle(); err != nil {
			return err
		}
	}
	return nil
}

func (s *baseBackupStreamer) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if err := s.ctx.Err(); err != nil {
			return written, err
		}
		n := len(p)
		if n > baseBackupChunkBytes {
			n = baseBackupChunkBytes
		}
		var err error
		if s.gz != nil {
			_, err = s.gz.Write(p[:n])
		} else {
			err = s.writeRaw(p[:n])
		}
		if err != nil {
			return written, err
		}
		s.bytesDone += uint64(n)
		written += n
		p = p[n:]
		s.progress.AddStreamed(int64(n))
		if s.bytesDone >= s.nextProgressMark {
			if err := writeProgressFrame(s.w, s.bytesDone); err != nil {
				return written, err
			}
			s.nextProgressMark = s.bytesDone + baseBackupProgressInterval
		}
	}
	return written, nil
}

// MAX_RATE bounds in kB/s (basebackup_throttle.h MAX_RATE_LOWER/UPPER).
const (
	maxRateLower = 32
	maxRateUpper = 1048576
)

// throttle sleeps until the bytes sent so far fit within MAX_RATE.
func (s *baseBackupStreamer) throttle() error {
	if s.maxRateBytes <= 0 {
		return nil
	}
	due := s.start.Add(time.Duration(float64(s.rawDone) / float64(s.maxRateBytes) * float64(time.Second)))
	wait := time.Until(due)
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-t.C:
		return nil
	}
}

// castagnoliTable is the CRC-32C (Castagnoli) table used for backup
// manifest per-file checksums. PG's default MANIFEST_CHECKSUMS is
// CRC32C; its INIT/FIN convention (init ^0, final XOR ^0) matches Go's
// crc32.Checksum, and pg_checksum_final memcpy's the native (little-
// endian on amd64) 4-byte value before hex-encoding — so the manifest
// hex is the little-endian byte image of the CRC32C value.
var castagnoliTable = crc32.MakeTable(crc32.Castagnoli)

// manifestChecksumKind enumerates the per-file checksum algorithms the
// backup manifest can carry. Mirrors PG's pg_checksum_type.
type manifestChecksumKind int

const (
	mckCRC32C manifestChecksumKind = iota // PG default
	mckNone
	mckSHA224
	mckSHA256
	mckSHA384
	mckSHA512
)

// parseManifestChecksumKind maps a MANIFEST_CHECKSUMS option value
// (already upper-cased; "" means the client omitted it) to a kind.
// Returns false for an unrecognised algorithm.
func parseManifestChecksumKind(s string) (manifestChecksumKind, bool) {
	switch s {
	case "", "CRC32C":
		return mckCRC32C, true
	case "NONE":
		return mckNone, true
	case "SHA224":
		return mckSHA224, true
	case "SHA256":
		return mckSHA256, true
	case "SHA384":
		return mckSHA384, true
	case "SHA512":
		return mckSHA512, true
	default:
		return mckCRC32C, false
	}
}

// algoName returns the manifest "Checksum-Algorithm" string for a kind,
// matching PG's pg_checksum_type_name output.
func (k manifestChecksumKind) algoName() string {
	switch k {
	case mckCRC32C:
		return "CRC32C"
	case mckSHA224:
		return "SHA224"
	case mckSHA256:
		return "SHA256"
	case mckSHA384:
		return "SHA384"
	case mckSHA512:
		return "SHA512"
	default:
		return "NONE"
	}
}

// checksumFile computes the lowercase-hex per-file checksum for `data`
// under kind `k`. The bool reports whether a checksum is emitted at all
// (false for mckNone, so the caller omits the Checksum-Algorithm fields,
// matching PG's CHECKSUM_TYPE_NONE branch in AddFileToBackupManifest).
func (k manifestChecksumKind) checksumFile(data []byte) (string, bool) {
	switch k {
	case mckNone:
		return "", false
	case mckCRC32C:
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], crc32.Checksum(data, castagnoliTable))
		return hex.EncodeToString(b[:]), true
	case mckSHA224:
		sum := sha256.Sum224(data)
		return hex.EncodeToString(sum[:]), true
	case mckSHA256:
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]), true
	case mckSHA384:
		sum := sha512.Sum384(data)
		return hex.EncodeToString(sum[:]), true
	case mckSHA512:
		sum := sha512.Sum512(data)
		return hex.EncodeToString(sum[:]), true
	default:
		return "", false
	}
}

// manifestEntry is one Files[] record in the backup manifest: a file
// shipped in the base tar, with the metadata pg_verifybackup needs to
// cross-check it against the extracted backup.
type manifestEntry struct {
	path  string    // slash path relative to the data directory
	size  int64     // byte length as shipped
	mtime time.Time // tar-header mtime (reported as GMT in the manifest)
	algo  string    // "Checksum-Algorithm" value; "" if mckNone
	cksum string    // lowercase-hex digest; "" if mckNone
}

// emitBaseBackupTar walks `dataDir` and writes a POSIX ustar archive
// into `out`. Ordering: `backup_label` first, then everything except
// `global/pg_control` in lexical order, then `global/pg_control`
// last. Excluded entries (see `baseBackupExcluded`) are skipped.
//
// It also returns the per-file metadata for the backup manifest, in the
// same order the files are shipped (PG appends manifest entries as it
// streams). `mck` selects the per-file checksum algorithm. WAL segments
// under pg_wal/ are deliberately omitted from the manifest list — PG
// tracks needed WAL via "WAL-Ranges", never as Files[] entries, and a
// concurrent `-X stream` rewrites those segments on the client side,
// which would otherwise break checksum verification.
//
// pg_wal contents are never part of the directory walk — pg_wal is shipped
// as an empty directory (plus the archive_status/summaries empty subdirs PG
// emits), mirroring basebackup.c sendDir():1385-1407. When `includeWAL` is
// set (the BASE_BACKUP `WAL` option / `pg_basebackup -X fetch`), the in-range
// segments [walStartSeg, walEndSeg] are appended to the still-open tar after
// the data files, mirroring the basebackup.c:408-560 includewal block.
// `pgControlImage`, when non-nil, is shipped as `global/pg_control` instead of
// the bytes on disk: BASE_BACKUP patches the checkpoint fields for the backup's
// consumer only, and must leave the live cluster's control file alone
// (M0131-S29).
func emitBaseBackupTar(ctx context.Context, out io.Writer, dataDir, label string, startLSN, ckptLSN uint64, tli uint32, segSize int64, standby bool, mck manifestChecksumKind, includeWAL bool, walStartSeg uint64, walEnd func() (uint64, error), pgControlImage func() []byte, tblspcs []inPlaceTablespace, sendTblspcMap bool, warn func(string)) ([]manifestEntry, error) {
	tw := tar.NewWriter(out)

	var manifest []manifestEntry
	record := func(name string, data []byte, mtime time.Time) {
		slash := filepath.ToSlash(name)
		// WAL segments are manifest-tracked via WAL-Ranges, not Files[].
		if slash == "pg_wal" || strings.HasPrefix(slash, "pg_wal/") {
			return
		}
		algo, cksum := "", ""
		if name, ok := mck.checksumFile(data); ok {
			algo, cksum = mck.algoName(), name
		}
		manifest = append(manifest, manifestEntry{
			path:  slash,
			size:  int64(len(data)),
			mtime: mtime,
			algo:  algo,
			cksum: cksum,
		})
	}

	// 1. backup_label (synthetic).
	labelMTime := time.Now()
	labelBytes := buildBackupLabel(label, startLSN, ckptLSN, tli, segSize, standby)
	if err := writeTarFile(tw, "backup_label", labelBytes, labelMTime); err != nil {
		return nil, err
	}
	record("backup_label", labelBytes, labelMTime)

	// Then the tablespace_map file, if required (TABLESPACE_MAP, sent by
	// pg_basebackup for tar format); the pg_tblspc links are then not
	// shipped, as the map carries them (perform_base_backup's
	// sendtblspclinks = false). M0095-0005c.
	if sendTblspcMap {
		mapBytes := buildTablespaceMap(tblspcs)
		if err := writeTarFile(tw, "tablespace_map", mapBytes, labelMTime); err != nil {
			return nil, err
		}
		record("tablespace_map", mapBytes, labelMTime)
	}
	// sendDir does not descend into a tablespace directory that lies inside
	// PGDATA (ti->rpath); it is sent as its own archive.
	skipRpath := baseSkipRpath(tblspcs)

	// 2. Collect entries up-front so we can defer pg_control to the
	// end and skip excluded paths (collectBaseEntries, shared with the
	// PROGRESS size estimate).
	entries, pgControlPath, err := collectBaseEntries(dataDir, skipRpath, sendTblspcMap, warn)
	if err != nil {
		return nil, err
	}

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.link != "" {
			if err := writeTarSymlink(tw, e.rel, e.link, e.info.ModTime()); err != nil {
				return nil, err
			}
			continue
		}
		if e.isFile {
			data, err := os.ReadFile(e.abs)
			if err != nil {
				return nil, err
			}
			if err := writeTarFileWithMode(tw, e.rel, data, e.info.ModTime(), e.info.Mode().Perm()); err != nil {
				return nil, err
			}
			record(e.rel, data, e.info.ModTime())
		} else {
			if err := writeTarDir(tw, e.rel+"/", e.info.ModTime(), e.info.Mode().Perm()); err != nil {
				return nil, err
			}
		}
	}

	// 3. pg_control last (upstream invariant for atomic recovery).
	if pgControlPath != "" {
		data := pgControlImage()
		if data == nil {
			var err error
			data, err = os.ReadFile(pgControlPath)
			if err != nil {
				return nil, err
			}
		}
		pgControlMTime := time.Now()
		if err := writeTarFileWithMode(tw, filepath.Join("global", "pg_control"), data, pgControlMTime, 0o600); err != nil {
			return nil, err
		}
		record(filepath.Join("global", "pg_control"), data, pgControlMTime)
	}

	// 4. WAL inclusion (-X fetch): append the [walStartSeg, walEndSeg]
	// segments to the still-open tar under pg_wal/, plus any timeline
	// history files. Mirrors the basebackup.c:408-560 includewal block,
	// including its contiguity sanity check. Appended WAL is intentionally
	// NOT recorded in the manifest Files[] — PG tracks it via WAL-Ranges.
	if includeWAL {
		walEndSeg, err := walEnd()
		if err != nil {
			return nil, err
		}
		if err := appendWALSegments(tw, dataDir, tli, segSize, walStartSeg, walEndSeg); err != nil {
			return nil, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	return manifest, nil
}

// baseEntry is one member of base.tar that the data directory walk found.
type baseEntry struct {
	abs    string
	rel    string
	info   fs.FileInfo
	isFile bool
	link   string // symlink target: a pg_tblspc/<oid> link entry
}

// baseSkipRpath is the set of tablespace directories inside PGDATA that
// sendDir does not descend into (ti->rpath): each is its own archive.
func baseSkipRpath(tblspcs []inPlaceTablespace) map[string]bool {
	skipRpath := make(map[string]bool, len(tblspcs))
	for _, ts := range tblspcs {
		if ts.rpath != "" {
			skipRpath[ts.rpath] = true
		}
	}
	return skipRpath
}

// collectBaseEntries walks dataDir as sendDir does: pg_control is returned
// apart (it goes last), excluded directories and pg_wal are entries without
// contents, and a symbolic link is followed only in pg_tblspc. A symlinked
// pg_wal or excluded directory is written as a directory
// (convert_link_to_directory); any other link or special file is skipped
// with sendDir's WARNING "skipping special file" (M0150-0117).
func collectBaseEntries(dataDir string, skipRpath map[string]bool, sendTblspcMap bool, warn func(string)) ([]baseEntry, string, error) {
	var pgControlPath string
	var entries []baseEntry
	asDir := func(path string, info fs.FileInfo) fs.FileInfo {
		if info.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Stat(path); err == nil && target.IsDir() {
				return target
			}
		}
		return info
	}
	err := filepath.Walk(dataDir, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dataDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// Defer pg_control to the end; record but don't queue.
		if rel == filepath.Join("global", "pg_control") {
			pgControlPath = path
			return nil
		}
		base := filepath.Base(rel)
		isLink := info.Mode()&os.ModeSymlink != 0
		// Directories whose contents are excluded, and pg_wal: the entry
		// itself only, a symlink written as a directory. pg_wal also gets the
		// archive_status and summaries subdirectories PG emits; its segments
		// are appended separately under -X fetch. Mirrors sendDir.
		if _, skip := excludeDirContents[base]; skip && (info.IsDir() || isLink) {
			entries = append(entries, baseEntry{abs: path, rel: rel, info: asDir(path, info)})
			return skipWalkEntry(info)
		}
		if filepath.ToSlash(rel) == "pg_wal" && (info.IsDir() || isLink) {
			d := asDir(path, info)
			entries = append(entries, baseEntry{abs: path, rel: rel, info: d})
			entries = append(entries, baseEntry{rel: filepath.Join("pg_wal", "archive_status"), info: d})
			entries = append(entries, baseEntry{rel: filepath.Join("pg_wal", "summaries"), info: d})
			return skipWalkEntry(info)
		}
		// Symbolic links are allowed in pg_tblspc only: each is shipped as a
		// tar symlink entry to its target (sendDir's S_ISLNK arm); the
		// tablespace's files follow as its own <oid>.tar. With a
		// tablespace_map the links are not shipped at all. M0095-0005c.
		inTblspc := filepath.ToSlash(filepath.Dir(rel)) == "pg_tblspc"
		if inTblspc && sendTblspcMap {
			return skipWalkEntry(info)
		}
		if inTblspc && isLink {
			target, lerr := os.Readlink(path)
			if lerr != nil {
				return fmt.Errorf("could not read symbolic link \"%s\": %w", path, lerr)
			}
			entries = append(entries, baseEntry{abs: path, rel: rel, info: info, link: target})
			return nil
		}
		// sendDir skips the excluded files by name before looking at their
		// type (goopg's control socket is one).
		if !info.IsDir() && isExcludedFile(base) {
			return nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			if warn != nil {
				warn(fmt.Sprintf("skipping special file \"%s\"", "./"+filepath.ToSlash(rel)))
			}
			return nil
		}
		// A directory that is a tablespace inside PGDATA (an in-place
		// pg_tblspc/<oid>, or a link target under PGDATA): ship the directory
		// entry into base.tar (so the placeholder exists) but do NOT recurse —
		// the tablespace's version dir + relfiles are streamed as a separate
		// <oid>.tar archive. Mirrors basebackup.c sendDir's skip_this_dir.
		if info.IsDir() && skipRpath[filepath.ToSlash(rel)] {
			entries = append(entries, baseEntry{abs: path, rel: rel, info: info})
			return filepath.SkipDir
		}
		entries = append(entries, baseEntry{abs: path, rel: rel, info: info, isFile: !info.IsDir()})
		return nil
	})
	return entries, pgControlPath, err
}

// tarMemberSize is what one member adds to a tar archive: its header, and a
// file's contents padded to the block size (sendDir's sizeonly arithmetic).
func tarMemberSize(isFile bool, size int64) int64 {
	const block = 512
	if !isFile {
		return block
	}
	return block + (size+block-1)/block*block
}

// baseEntriesSize is sendDir(".", sizeonly)'s result for the entries of
// base.tar; pg_control, backup_label and tablespace_map are not counted, as
// in perform_base_backup.
func baseEntriesSize(entries []baseEntry) int64 {
	var n int64
	for _, e := range entries {
		n += tarMemberSize(e.isFile, e.info.Size())
	}
	return n
}

// tablespaceSize is sendTablespace(sizeonly)'s result: the version
// directory's header and everything below it; 0 when it does not exist.
func tablespaceSize(ts inPlaceTablespace) (int64, error) {
	verAbs := filepath.Join(ts.dir, misc.TablespaceVersionDirectory)
	if _, err := os.Stat(verAbs); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var n int64
	err := filepath.Walk(verAbs, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		n += tarMemberSize(!info.IsDir(), info.Size())
		return nil
	})
	return n, err
}

// appendWALSegments scans <dataDir>/pg_wal and appends the WAL segments in
// the inclusive segment range [startSeg, endSeg] to the open tar, oldest
// first, followed by any timeline history files. It mirrors upstream's
// includewal logic: it enforces that the range is fully covered with no
// gaps (basebackup.c:484-520) and errors otherwise, since a backup that
// requested WAL but cannot supply the consistency range is unusable.
func appendWALSegments(tw *tar.Writer, dataDir string, tli uint32, segSize int64, startSeg, endSeg uint64) error {
	walDir := filepath.Join(dataDir, "pg_wal")
	des, err := os.ReadDir(walDir)
	if err != nil {
		return err
	}
	type walSeg struct {
		name  string
		segno uint64
	}
	var segs []walSeg
	var historyFiles []string
	for _, de := range des {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if _, segno, ok := xlog.ParseXLogFileName(name, segSize); ok {
			if segno >= startSeg && segno <= endSeg {
				segs = append(segs, walSeg{name: name, segno: segno})
			}
		} else if strings.HasSuffix(name, ".history") {
			historyFiles = append(historyFiles, name)
		}
	}
	// Oldest first, so a segment is shipped before it can be recycled
	// (compareWalFileNames in basebackup.c).
	sort.Slice(segs, func(i, j int) bool { return segs[i].segno < segs[j].segno })

	// Contiguity sanity check: the range must be fully covered.
	if len(segs) == 0 || segs[0].segno != startSeg {
		return fmt.Errorf("could not find WAL file %q", xlog.XLogFileName(tli, startSeg, segSize))
	}
	for i := 1; i < len(segs); i++ {
		if segs[i].segno != segs[i-1].segno+1 {
			return fmt.Errorf("could not find WAL file %q", xlog.XLogFileName(tli, segs[i-1].segno+1, segSize))
		}
	}
	if segs[len(segs)-1].segno != endSeg {
		return fmt.Errorf("could not find WAL file %q", xlog.XLogFileName(tli, endSeg, segSize))
	}

	for _, ws := range segs {
		data, err := os.ReadFile(filepath.Join(walDir, ws.name))
		if err != nil {
			return err
		}
		if err := writeTarFileWithMode(tw, "pg_wal/"+ws.name, data, time.Now(), 0o600); err != nil {
			return err
		}
	}
	// Timeline history files are tiny and useful for debugging; PG always
	// ships them all (basebackup.c:608-635). goopg single-timeline clusters
	// usually have none.
	sort.Strings(historyFiles)
	for _, h := range historyFiles {
		data, err := os.ReadFile(filepath.Join(walDir, h))
		if err != nil {
			return err
		}
		if err := writeTarFileWithMode(tw, "pg_wal/"+h, data, time.Now(), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// inPlaceTablespace is one tablespace found under $DataDir/pg_tblspc/<oid>
// (xlog.c do_pg_backup_start's tablespaceinfo). An external tablespace is a
// symlink pg_tblspc/<oid> -> LOCATION (CREATE TABLESPACE ... LOCATION '/dir');
// an in-place one (allow_in_place_tablespaces) is a directory there.
//   - path is ti->path: the link target for a symlink, "pg_tblspc/<oid>" for
//     an in-place directory. It is the tablespace list's spclocation and the
//     path of the <oid>.tar archive's 'n' frame.
//   - rpath is ti->rpath: the PGDATA-relative directory when the tablespace
//     lives inside PGDATA ("" otherwise); sendDir does not descend into it.
//   - dir is the directory read for the tablespace archive.
//   - relPath is "pg_tblspc/<oid>", the prefix of the manifest paths
//     (backup_manifest.c AddFileToBackupManifest with a valid spcoid).
type inPlaceTablespace struct {
	oid     uint32
	dir     string
	path    string
	rpath   string
	relPath string
	isLink  bool
}

// collectInPlaceTablespaces enumerates the tablespaces of a data directory by
// scanning pg_tblspc as do_pg_backup_start (xlog.c) does: numeric entries
// only; a symlink is an external tablespace, a directory an in-place one, any
// other file type is skipped. The result is sorted by OID so the archive
// stream and the tablespace-list result-set agree. M0095-0005c added the
// symlink arm.
func collectInPlaceTablespaces(dataDir string) ([]inPlaceTablespace, error) {
	tblspcDir := filepath.Join(dataDir, "pg_tblspc")
	ents, err := os.ReadDir(tblspcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []inPlaceTablespace
	for _, e := range ents {
		name := e.Name()
		if name == "" || name[0] < '1' || name[0] > '9' {
			continue
		}
		oid, perr := strconv.ParseUint(name, 10, 32)
		if perr != nil {
			continue // non-numeric entry is not a tablespace
		}
		full := filepath.Join(tblspcDir, name)
		ts := inPlaceTablespace{oid: uint32(oid), relPath: "pg_tblspc/" + name}
		switch {
		case e.Type()&os.ModeSymlink != 0:
			target, lerr := os.Readlink(full)
			if lerr != nil {
				continue // PG: WARNING "could not read symbolic link", skipped
			}
			ts.isLink = true
			ts.path = target
			ts.dir = target
			if !filepath.IsAbs(target) {
				ts.dir = filepath.Join(tblspcDir, target)
			}
			prefix := filepath.Clean(dataDir) + string(filepath.Separator)
			if len(target) > len(prefix) && strings.HasPrefix(target, prefix) {
				ts.rpath = filepath.ToSlash(target[len(prefix):])
			}
		case e.IsDir():
			ts.dir = full
			ts.path = ts.relPath
			ts.rpath = ts.relPath
		default:
			continue
		}
		out = append(out, ts)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].oid < out[j].oid })
	return out, nil
}

// buildTablespaceMap is the tablespace_map file do_pg_backup_start builds:
// one "<oid> <link target>" line per symlinked tablespace, the target
// backslash-escaped before '\n', '\r' and '\\'. In-place tablespaces are
// not listed. M0095-0005c.
func buildTablespaceMap(tblspcs []inPlaceTablespace) []byte {
	var b strings.Builder
	for _, ts := range tblspcs {
		if !ts.isLink {
			continue
		}
		b.WriteString(strconv.FormatUint(uint64(ts.oid), 10))
		b.WriteByte(' ')
		for _, c := range []byte(ts.path) {
			if c == '\n' || c == '\r' || c == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		}
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// emitTablespaceTar streams the contents of one in-place tablespace as a
// standalone POSIX-ustar archive (the <oid>.tar member). Per upstream
// sendTablespace (basebackup.c:1136), only the version directory
// (PG_<major>_<catversion>) and its files are shipped, with tar paths made
// relative to the tablespace directory — i.e. the version dir entry plus
// "<version-dir>/<relfile>" for each file. Manifest entries are recorded with
// their PGDATA-relative path ("pg_tblspc/<oid>/<version-dir>/<relfile>") so the
// backup manifest covers tablespace files too.
func emitTablespaceTar(ctx context.Context, out io.Writer, ts inPlaceTablespace, mck manifestChecksumKind) ([]manifestEntry, error) {
	tw := tar.NewWriter(out)
	var manifest []manifestEntry

	verDir := misc.TablespaceVersionDirectory
	verAbs := filepath.Join(ts.dir, verDir)

	// The version directory may not exist if the tablespace was created
	// outside goopg's CREATE TABLESPACE path; treat its absence as an empty
	// tablespace (no error), mirroring sendTablespace's ENOENT tolerance.
	verInfo, err := os.Stat(verAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, tw.Close()
		}
		return nil, err
	}

	// Directory entry for the version dir itself (permission carrier).
	if err := writeTarDir(tw, verDir+"/", verInfo.ModTime(), verInfo.Mode().Perm()); err != nil {
		return nil, err
	}

	err = filepath.Walk(verAbs, func(path string, info fs.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == verAbs {
			return nil // already emitted the version-dir entry
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(ts.dir, path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return writeTarDir(tw, rel+"/", info.ModTime(), info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := writeTarFileWithMode(tw, rel, data, info.ModTime(), info.Mode().Perm()); err != nil {
			return err
		}
		algo, cksum := "", ""
		if name, ok := mck.checksumFile(data); ok {
			algo, cksum = mck.algoName(), name
		}
		manifest = append(manifest, manifestEntry{
			path:  ts.relPath + "/" + filepath.ToSlash(rel),
			size:  int64(len(data)),
			mtime: info.ModTime(),
			algo:  algo,
			cksum: cksum,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return manifest, nil
}

// writeTarFile / writeTarFileWithMode / writeTarDir are thin
// helpers over archive/tar that pin the upstream POSIX-ustar
// conventions: uid/gid 0, sensible defaults for missing fields.
func writeTarFile(tw *tar.Writer, name string, content []byte, mtime time.Time) error {
	return writeTarFileWithMode(tw, name, content, mtime, 0o600)
}

func writeTarFileWithMode(tw *tar.Writer, name string, content []byte, mtime time.Time, mode os.FileMode) error {
	hdr := &tar.Header{
		Name:     filepath.ToSlash(name),
		Size:     int64(len(content)),
		Mode:     int64(mode),
		ModTime:  mtime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(content)
	return err
}

// writeTarSymlink writes a symbolic-link entry, as _tarWriteHeader does for
// a pg_tblspc link (tarCreateHeader with a linktarget: type '2', mode 0777).
func writeTarSymlink(tw *tar.Writer, name, target string, mtime time.Time) error {
	return tw.WriteHeader(&tar.Header{
		Name:     filepath.ToSlash(name),
		Linkname: target,
		Mode:     0o777,
		ModTime:  mtime,
		Typeflag: tar.TypeSymlink,
		Format:   tar.FormatUSTAR,
	})
}

// skipWalkEntry skips a walked entry: the whole subtree of a directory, the
// entry alone otherwise.
func skipWalkEntry(info fs.FileInfo) error {
	if info.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

func writeTarDir(tw *tar.Writer, name string, mtime time.Time, mode os.FileMode) error {
	hdr := &tar.Header{
		Name:     filepath.ToSlash(name),
		Mode:     int64(mode),
		ModTime:  mtime,
		Typeflag: tar.TypeDir,
		Format:   tar.FormatUSTAR,
	}
	return tw.WriteHeader(hdr)
}

// buildBackupLabel constructs the synthetic backup_label file
// contents per upstream `build_backup_content` in
// postgres/src/backend/access/transam/xlogbackup.c. START WAL
// LOCATION is the checkpoint's redo point; CHECKPOINT LOCATION is the
// checkpoint RECORD's start LSN — distinct since A9-checkpoint-opcode
// (an ONLINE checkpoint's record is preceded by XLOG_RUNNING_XACTS,
// so the record at redo is no longer the checkpoint; a PG standby
// reads the record AT this LSN and fails with "invalid resource
// manager ID in checkpoint record" if it finds anything else).
func buildBackupLabel(label string, startLSN, ckptLSN uint64, tli uint32, segSize int64, standby bool) []byte {
	if label == "" {
		label = "goopg base backup"
	}
	// Shared with pg_backup_stop's labelfile (M0149-0077k).
	return executor.BuildBackupLabel(label, startLSN, ckptLSN, tli, segSize, time.Now(), standby)
}

// buildBackupManifest renders a PG-version-2 backup manifest (the JSON
// document pg_basebackup writes to `backup_manifest` and pg_verifybackup
// validates). Byte-for-byte field ordering and whitespace mirror
// backup_manifest.c so the trailing SHA-256 "Manifest-Checksum" — which
// is computed over every byte up to but not including that field — comes
// out identical to upstream.
//
//	{ "PostgreSQL-Backup-Manifest-Version": 2,
//	"System-Identifier": <sysid>,
//	"Files": [
//	{ "Path": ..., "Size": ..., "Last-Modified": ..., "Checksum-Algorithm": ..., "Checksum": ... },
//	...
//	],
//	"WAL-Ranges": [
//	{ "Timeline": <tli>, "Start-LSN": "X/X", "End-LSN": "X/X" }
//	],
//	"Manifest-Checksum": "<sha256hex>"}
//
// forceEncode hex-encodes every path (PG's MANIFEST_OPTION_FORCE_ENCODE /
// --manifest-force-encode); otherwise valid-UTF-8 paths use "Path" and
// only non-UTF-8 paths fall back to "Encoded-Path".
func buildBackupManifest(entries []manifestEntry, sysID uint64, tli uint32, startLSN, endLSN uint64, forceEncode bool) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "{ \"PostgreSQL-Backup-Manifest-Version\": 2,\n")
	fmt.Fprintf(&b, "\"System-Identifier\": %d,\n", sysID)
	b.WriteString("\"Files\": [")
	for i, e := range entries {
		if i == 0 {
			b.WriteByte('\n')
		} else {
			b.WriteString(",\n")
		}
		if forceEncode || !utf8.ValidString(e.path) {
			fmt.Fprintf(&b, "{ \"Encoded-Path\": \"%s\", ", hex.EncodeToString([]byte(e.path)))
		} else {
			fmt.Fprintf(&b, "{ \"Path\": %s, ", encodeJSONString(e.path))
		}
		fmt.Fprintf(&b, "\"Size\": %d, ", e.size)
		fmt.Fprintf(&b, "\"Last-Modified\": \"%s\"", e.mtime.UTC().Format("2006-01-02 15:04:05")+" GMT")
		if e.algo != "" {
			fmt.Fprintf(&b, ", \"Checksum-Algorithm\": \"%s\", \"Checksum\": \"%s\"", e.algo, e.cksum)
		}
		b.WriteString(" }")
	}
	// Terminate Files[] and open WAL-Ranges (AddWALInfoToBackupManifest).
	b.WriteString("\n],\n")
	b.WriteString("\"WAL-Ranges\": [\n")
	fmt.Fprintf(&b, "{ \"Timeline\": %d, \"Start-LSN\": \"%s\", \"End-LSN\": \"%s\" }",
		tli, formatLSN(startLSN), formatLSN(endLSN))
	b.WriteString("\n],\n")

	// SHA-256 over everything written so far (always SHA-256 regardless
	// of the per-file checksum algorithm — SendBackupManifest invariant).
	sum := sha256.Sum256(b.Bytes())
	fmt.Fprintf(&b, "\"Manifest-Checksum\": \"%s\"}\n", hex.EncodeToString(sum[:]))
	return b.Bytes()
}

// encodeJSONString renders s as a JSON string literal (including the
// surrounding quotes), matching PG's escape_json for the manifest path.
func encodeJSONString(s string) string {
	buf, _ := json.Marshal(s)
	return string(buf)
}

// streamBackupManifest sends the manifest over the open CopyOut stream:
// first the 'm' begin-manifest marker (bbsink_copystream_begin_manifest),
// then the manifest bytes in 'd' CopyData frames chunked like the tar
// stream (bbsink_copystream_manifest_contents). No explicit terminator —
// the caller's CopyDone closes the stream.
func streamBackupManifest(w *libpq.FrameWriter, manifest []byte) error {
	if err := w.WriteCopyData([]byte{'m'}); err != nil {
		return err
	}
	// review/260831 NB-19: one buffer for every chunk, not one per chunk —
	// WriteCopyData writes synchronously and keeps nothing.
	var chunkBuf []byte
	for len(manifest) > 0 {
		n := len(manifest)
		if n > baseBackupChunkBytes {
			n = baseBackupChunkBytes
		}
		if cap(chunkBuf) < 1+n {
			chunkBuf = make([]byte, 1+n)
		}
		buf := chunkBuf[:1+n]
		buf[0] = 'd'
		copy(buf[1:], manifest[:n])
		if err := w.WriteCopyData(buf); err != nil {
			return err
		}
		manifest = manifest[n:]
	}
	return nil
}

// baseBackupOptions is the parsed form of the optional `(...)` block.
type baseBackupOptions struct {
	Label    string
	Progress bool
	Manifest string // "yes" | "no" | "force-encode" | ""
	// ManifestChecksums names the per-file checksum algorithm the
	// client requested for the manifest (PG's MANIFEST_CHECKSUMS
	// option). Empty means the client did not send it; pg_basebackup
	// defaults to CRC32C. Recognised: "NONE", "CRC32C", "SHA224",
	// "SHA256", "SHA384", "SHA512" (case-insensitive).
	ManifestChecksums string
	Target            string // "client" by default; goopg ignores non-client targets
	Wait              int    // 0 means "don't wait for WAL"; goopg treats both the same
	// IncludeWAL is the upstream BASE_BACKUP `WAL` boolean. pg_basebackup
	// sets it for `-X fetch` (FETCH_WAL) — see pg_basebackup.c:1905-1906
	// (`AppendPlainCommandOption(&buf, ..., "WAL")`). When set the server
	// appends the in-range pg_wal segments to the backup tar instead of
	// relying on a concurrent `-X stream` walsender connection.
	IncludeWAL bool
	// MaxRate is MAX_RATE in kB/s (0 = unthrottled; basebackup_throttle.c).
	// MaxRateSet records that the option was given, so an out-of-range value
	// is reported with PG's range error.
	MaxRate    int64
	MaxRateSet bool
	// TargetDetail is TARGET_DETAIL (nil when absent); Compression is the
	// COMPRESSION algorithm ("" when absent) and CompressionDetail its
	// COMPRESSION_DETAIL (nil when absent). M0095-0005h.
	TargetDetail      *string
	Compression       string
	CompressionDetail *string
	// TablespaceMap is TABLESPACE_MAP (opt->sendtblspcmapfile): include a
	// tablespace_map file and omit the pg_tblspc links. M0095-0005c.
	TablespaceMap bool
}

// parseBaseBackupOptions parses upstream PG17+ grammar
// `BASE_BACKUP [( opt ['val'], ... )]`. Legacy keyword form
// (`BASE_BACKUP LABEL 'x' PROGRESS ...`) is also accepted because
// older clients still emit it; both shapes map onto the same struct.
func parseBaseBackupOptions(raw string) (baseBackupOptions, error) {
	var opts baseBackupOptions
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, ";")
	if raw == "" {
		return opts, nil
	}
	if strings.HasPrefix(raw, "(") {
		end := strings.LastIndex(raw, ")")
		if end < 0 {
			return opts, errors.New("BASE_BACKUP: unterminated '(' in options")
		}
		body := raw[1:end]
		return parseBaseBackupOptionList(body)
	}
	return parseBaseBackupLegacyKeywords(raw)
}

func parseBaseBackupOptionList(body string) (baseBackupOptions, error) {
	var opts baseBackupOptions
	parts := splitOptionsCSV(body)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		key, val := splitOptionKV(p)
		switch strings.ToUpper(key) {
		case "LABEL":
			opts.Label = trimSingleQuotes(val)
		case "PROGRESS":
			opts.Progress = true
		case "MANIFEST":
			opts.Manifest = strings.ToLower(trimSingleQuotes(val))
		case "TARGET":
			opts.Target = strings.ToLower(trimSingleQuotes(val))
		case "WAIT":
			if val != "" {
				n, err := strconv.Atoi(strings.TrimSpace(val))
				if err != nil {
					return opts, fmt.Errorf("BASE_BACKUP: invalid WAIT value %q", val)
				}
				opts.Wait = n
			}
		case "MANIFEST_CHECKSUMS":
			opts.ManifestChecksums = strings.ToUpper(trimSingleQuotes(val))
		case "WAL":
			// PG15+ sends `WAL` as a bare boolean option (no value) for
			// `-X fetch`. defGetBoolean treats a value-less option as true;
			// honour an explicit false ('f'/'off'/'0') for completeness.
			opts.IncludeWAL = parseOptionBool(val, true)
		case "MAX_RATE":
			n, err := strconv.ParseInt(strings.TrimSpace(trimSingleQuotes(val)), 10, 64)
			if err != nil {
				return opts, fmt.Errorf("MAX_RATE requires an integer value")
			}
			opts.MaxRate, opts.MaxRateSet = n, true
		case "TABLESPACE_MAP":
			opts.TablespaceMap = parseOptionBool(val, true)
		case "TARGET_DETAIL":
			d := trimSingleQuotes(val)
			opts.TargetDetail = &d
		case "COMPRESSION":
			name := trimSingleQuotes(val)
			alg, ok := parseCompressAlgorithm(name)
			if !ok {
				return opts, fmt.Errorf("unrecognized compression algorithm: \"%s\"", name)
			}
			opts.Compression = alg
		case "COMPRESSION_DETAIL":
			d := trimSingleQuotes(val)
			opts.CompressionDetail = &d
		case "CHECKPOINT", "VERIFY_CHECKSUMS",
			"NOVERIFY_CHECKSUMS", "INCREMENTAL":
			// Accept but ignore — they don't affect what the v0
			// emitter produces and rejecting them would break
			// vanilla pg_basebackup invocations.
		default:
			// Unknown keys are tolerated for forward compatibility
			// with upstream additions.
		}
	}
	return opts, nil
}

func parseBaseBackupLegacyKeywords(raw string) (baseBackupOptions, error) {
	var opts baseBackupOptions
	toks := tokenizeLegacyOptions(raw)
	for i := 0; i < len(toks); i++ {
		t := strings.ToUpper(toks[i])
		switch t {
		case "LABEL":
			if i+1 < len(toks) {
				opts.Label = trimSingleQuotes(toks[i+1])
				i++
			}
		case "PROGRESS":
			opts.Progress = true
		case "WAL":
			// Legacy walsender clients (`BASE_BACKUP ... WAL`) request
			// in-tar WAL with a bare keyword; it never carries a value.
			opts.IncludeWAL = true
		case "MANIFEST":
			if i+1 < len(toks) {
				opts.Manifest = strings.ToLower(trimSingleQuotes(toks[i+1]))
				i++
			}
		case "WAIT":
			if i+1 < len(toks) {
				if n, err := strconv.Atoi(toks[i+1]); err == nil {
					opts.Wait = n
				}
				i++
			}
		}
	}
	return opts, nil
}

// parseOptionBool interprets a BASE_BACKUP boolean option value the way
// upstream defGetBoolean does: an absent value means "present, so true",
// while an explicit value is parsed as a PG boolean literal.
func parseOptionBool(val string, defaultWhenEmpty bool) bool {
	val = strings.TrimSpace(trimSingleQuotes(val))
	if val == "" {
		return defaultWhenEmpty
	}
	switch strings.ToLower(val) {
	case "f", "false", "off", "0", "n", "no":
		return false
	default:
		return true
	}
}

// splitOptionsCSV splits at commas that aren't inside single quotes.
func splitOptionsCSV(body string) []string {
	var out []string
	depth := 0
	inQuote := false
	start := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch c {
		case '\'':
			inQuote = !inQuote
		case '(':
			if !inQuote {
				depth++
			}
		case ')':
			if !inQuote {
				depth--
			}
		case ',':
			if !inQuote && depth == 0 {
				out = append(out, body[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, body[start:])
	return out
}

func splitOptionKV(p string) (string, string) {
	// "KEY 'value'" or "KEY value" or bare "KEY".
	sp := strings.IndexAny(p, " \t")
	if sp < 0 {
		return p, ""
	}
	return strings.TrimSpace(p[:sp]), strings.TrimSpace(p[sp+1:])
}

func trimSingleQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
	}
	return s
}

// tokenizeLegacyOptions splits on whitespace while keeping
// single-quoted strings together.
func tokenizeLegacyOptions(raw string) []string {
	var out []string
	inQuote := false
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '\'':
			inQuote = !inQuote
			cur.WriteByte(c)
		case (c == ' ' || c == '\t') && !inQuote:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// writeBackupEnd is the primary arm of do_pg_backup_stop for BASE_BACKUP: it
// writes XLOG_BACKUP_END (main data: the backup's start point), switches to a
// new segment so the backup's last segment can be archived, and writes the
// backup history file into pg_wal, announced to the archiver. It returns the
// record's end, the backup's stop point. M0149-0023d.
func (s *Handler) writeBackupEnd(start0, ckpt0 uint64, tli uint32, segSize int64, label string) (uint64, error) {
	rec, err := xlog.EncodeBackupEndPG(start0)
	if err != nil {
		return 0, err
	}
	_, end, err := s.cfg.WAL.Append(rec)
	if err != nil {
		return 0, err
	}
	if _, err := s.cfg.WAL.SwitchSegment(); err != nil {
		return 0, err
	}
	if err := s.cfg.WAL.FlushUpTo(s.cfg.WAL.WrittenLSN()); err != nil {
		return 0, err
	}
	if label == "" {
		label = "goopg base backup"
	}
	hist := xlog.BackupHistoryFileName(tli, start0, segSize)
	content := executor.BuildBackupHistory(label, start0, ckpt0, tli, end, s.cfg.WAL.TimelineID(), segSize, time.Now(), time.Now())
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "pg_wal", hist), content, fileperm.File()); err != nil {
		return 0, fmt.Errorf("could not write file \"%s\": %w", filepath.Join("pg_wal", hist), err)
	}
	s.cfg.WAL.Archiver().Notify(hist)
	return end, nil
}
