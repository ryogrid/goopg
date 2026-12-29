package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/storage/file"
)

// BackupLabelFile and BackupLabelOld are backup_label's name in the data
// directory and the name it is renamed to once recovery has used it
// (BACKUP_LABEL_FILE / BACKUP_LABEL_OLD, xlog.h).
const (
	BackupLabelFile = "backup_label"
	BackupLabelOld  = "backup_label.old"
)

// BackupLabel is what read_backup_label (xlogrecovery.c) takes from
// backup_label: the backup's redo start (START WAL LOCATION), its
// checkpoint record (CHECKPOINT LOCATION) and START TIMELINE, all PG
// (0-based) values. TLI is 0 when the label has no START TIMELINE line
// (labels from before PG 11), in which case the redo segment's timeline
// applies.
type BackupLabel struct {
	StartLSN      uint64
	CheckpointLSN uint64
	TLI           uint32
	FromStandby   bool
	// EndRequired says that recovery must reach the end of the backup
	// (BACKUP METHOD: streamed).
	EndRequired bool
}

// ReadBackupLabel reads dataDir/backup_label. ok is false when there is
// none; a label that does not parse is read_backup_label's FATAL
// `invalid data in file "backup_label"`.
func ReadBackupLabel(dataDir string) (BackupLabel, bool, error) {
	var bl BackupLabel
	b, err := os.ReadFile(filepath.Join(dataDir, BackupLabelFile))
	if errors.Is(err, os.ErrNotExist) {
		return bl, false, nil
	}
	if err != nil {
		return bl, false, &RecoveryFatalError{Msg: fmt.Sprintf("could not read file \"%s\": %v", BackupLabelFile, err)}
	}
	invalid := &RecoveryFatalError{Msg: fmt.Sprintf("invalid data in file \"%s\"", BackupLabelFile)}
	var haveStart, haveCkpt bool
	for line := range strings.SplitSeq(string(b), "\n") {
		var hi, lo uint32
		var tli uint32
		var from string
		switch {
		case strings.HasPrefix(line, "START WAL LOCATION: "):
			// "START WAL LOCATION: %X/%X (file %08X%16s)"
			if _, err := fmt.Sscanf(line, "START WAL LOCATION: %X/%X (file %08X", &hi, &lo, &tli); err != nil {
				return bl, false, invalid
			}
			bl.StartLSN = uint64(hi)<<32 | uint64(lo)
			if bl.TLI == 0 {
				bl.TLI = tli
			}
			haveStart = true
		case strings.HasPrefix(line, "CHECKPOINT LOCATION: "):
			if _, err := fmt.Sscanf(line, "CHECKPOINT LOCATION: %X/%X", &hi, &lo); err != nil {
				return bl, false, invalid
			}
			bl.CheckpointLSN = uint64(hi)<<32 | uint64(lo)
			haveCkpt = true
		case line == "BACKUP METHOD: streamed":
			bl.EndRequired = true
		case strings.HasPrefix(line, "BACKUP FROM: "):
			if _, err := fmt.Sscanf(line, "BACKUP FROM: %s", &from); err == nil {
				bl.FromStandby = from == "standby"
			}
		case strings.HasPrefix(line, "START TIMELINE: "):
			if _, err := fmt.Sscanf(line, "START TIMELINE: %d", &tli); err != nil {
				return bl, false, invalid
			}
			// "START TIMELINE" must agree with the redo segment's timeline.
			if haveStart && tli != bl.TLI {
				return bl, false, invalid
			}
			bl.TLI = tli
		}
	}
	if !haveStart || !haveCkpt {
		return bl, false, invalid
	}
	return bl, true, nil
}

// StartingBackupRecoveryMessage is the LOG line InitWalRecovery writes when
// it starts from a backup_label.
func (bl BackupLabel) StartingBackupRecoveryMessage() string {
	return fmt.Sprintf("starting backup recovery with redo LSN %X/%X, checkpoint LSN %X/%X, on timeline ID %d",
		uint32(bl.StartLSN>>32), uint32(bl.StartLSN), uint32(bl.CheckpointLSN>>32), uint32(bl.CheckpointLSN), bl.TLI)
}

// CheckControl: pg_control of a backup made on a standby must say so too.
func (bl BackupLabel) CheckControl(dataDir string) error {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil || !bl.FromStandby || cd.State == control.DBStateInArchiveRecovery || cd.State == control.DBStateShutdownedInRecovery {
		return err
	}
	return &RecoveryFatalError{Msg: "backup_label contains data inconsistent with control file",
		Hint: "This means that the backup is corrupted and you will have to use another backup for recovery."}
}

// Adopt is what InitWalRecovery and StartupXLOG do with a backup_label: the
// checkpoint it names becomes pg_control's, from where recovery begins, and the
// file is renamed. Without the rename a crash later would start here again;
// without the change of pg_control it would start behind WAL that is needed.
//
// ok is false, and nothing is changed, if the checkpoint record or its redo
// point is not in pg_wal. A standby gets them from elsewhere; without a signal
// file that is an error.
func (bl BackupLabel) Adopt(dataDir string, standby bool) (ok bool, err error) {
	return bl.adopt(dataDir, standby, nil)
}

// adopt is Adopt with the function that names the segment files; nil takes those
// of the newest timeline.
func (bl BackupLabel) adopt(dataDir string, standby bool, find func(uint64) (string, error)) (ok bool, err error) {
	walDir := filepath.Join(dataDir, "pg_wal")
	first, segSize, err := walDirSegment(walDir, 0)
	if err != nil {
		return false, err
	}
	hint := fmt.Sprintf("If you are restoring from a backup, touch \"%[1]s/recovery.signal\" or \"%[1]s/standby.signal\" and add required recovery options.\n"+
		"If you are not restoring from a backup, try removing the file \"%[1]s/backup_label\".\n"+
		"Be careful: removing \"%[1]s/backup_label\" will result in a corrupt cluster if restoring from a backup.", dataDir)
	var cp ReplayedCheckpoint
	if first >= 0 {
		if cp, ok, err = readCheckpointRecord(walDir, segSize, bl.CheckpointLSN, find); err != nil {
			return false, err
		}
	}
	if !ok {
		if standby {
			return false, nil
		}
		return false, &RecoveryFatalError{Hint: hint, Msg: fmt.Sprintf("could not locate required checkpoint record at %X/%X", uint32(bl.CheckpointLSN>>32), uint32(bl.CheckpointLSN))}
	}
	redo := cp.Fields.RedoLSN0
	if redo < bl.CheckpointLSN {
		if ok, err = recordAt(walDir, segSize, redo, find); err != nil {
			return false, err
		}
	}
	if !ok {
		if standby {
			return false, nil
		}
		return false, &RecoveryFatalError{Hint: hint, Msg: fmt.Sprintf("could not find redo location %X/%X referenced by checkpoint record at %X/%X",
			uint32(redo>>32), uint32(redo), uint32(bl.CheckpointLSN>>32), uint32(bl.CheckpointLSN))}
	}
	err = control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		bl.setBackup(cd, redo)
		cp.setCheckPoint(cd)
		cd.State = control.DBStateInArchiveRecovery
		if cd.MinRecoveryPoint < redo {
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = redo, cp.Fields.ThisTLI
		}
	})
	if err != nil {
		return false, err
	}
	return true, RenameBackupLabel(dataDir)
}

// setBackup makes recovery wait for the end of the backup. A primary writes a
// record for it; on a standby pg_control, copied last, has the position.
func (bl BackupLabel) setBackup(cd *control.ControlFileData, redo uint64) {
	cd.BackupStartPoint, cd.BackupEndRequired, cd.BackupEndPoint = redo, bl.EndRequired, 0
	if bl.FromStandby {
		cd.BackupEndPoint = cd.MinRecoveryPoint
	}
}

// ClearBackup is ReachedEndOfBackup: recovery has replayed the WAL up to end,
// where the backup is complete.
func ClearBackup(dataDir string, end uint64) error {
	return control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		if cd.MinRecoveryPoint < end {
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = end, max(cd.MinRecoveryPointTLI, cd.CheckPointCopyThisTLI)
		}
		cd.BackupStartPoint, cd.BackupEndPoint, cd.BackupEndRequired = 0, 0, false
	})
}

func errBackupEndMissing() error {
	return &RecoveryFatalError{Msg: "WAL ends before end of online backup",
		Hint: "All WAL generated while online backup was taken must be available at recovery."}
}

// CheckBackup is what recovery does with the backup of pg_control when it has
// replayed the WAL up to end; ended says that the record of the end was there.
// last is set if no more WAL comes.
func CheckBackup(dataDir string, end uint64, ended, last bool) error {
	cd, err := control.ReadControlFile(dataDir)
	if err != nil || cd == nil || cd.BackupStartPoint == 0 {
		return err
	}
	ended = ended || cd.BackupEndPoint != 0 && cd.BackupEndPoint <= end
	if !ended && (cd.BackupEndRequired || cd.BackupEndPoint != 0) {
		if last {
			return errBackupEndMissing()
		}
		return nil
	}
	return ClearBackup(dataDir, end)
}

// AdoptLocation is Adopt for a standby whose WAL from the checkpoint on is
// still to come. pg_control keeps the later values of the counters.
func (bl BackupLabel) AdoptLocation(dataDir string) error {
	err := control.UpdateControlFile(dataDir, func(cd *control.ControlFileData) {
		bl.setBackup(cd, bl.StartLSN)
		cd.CheckPoint, cd.CheckPointCopyRedo = bl.CheckpointLSN, bl.StartLSN
		if bl.TLI != 0 {
			cd.CheckPointCopyThisTLI = bl.TLI
		}
	})
	if err != nil {
		return err
	}
	return RenameBackupLabel(dataDir)
}

// RenameBackupLabel renames backup_label to backup_label.old, durably.
func RenameBackupLabel(dataDir string) error {
	if err := os.Rename(filepath.Join(dataDir, BackupLabelFile), filepath.Join(dataDir, BackupLabelOld)); err != nil {
		return &RecoveryFatalError{Msg: fmt.Sprintf("could not rename file \"%s\" to \"%s\": %v", BackupLabelFile, BackupLabelOld, err)}
	}
	d, err := os.Open(dataDir)
	if err != nil {
		return err
	}
	defer d.Close()
	return file.Sync(d)
}

// IsBackupEnd reports whether r is the XLOG_BACKUP_END record of the backup
// that began at start.
func IsBackupEnd(r Record, start uint64) bool {
	return r.XLog != nil && r.XLog.Header.Rmid == RmgrXLog && r.XLog.Header.Info&XLRRmgrInfoMask == xlogXLogBackupEnd &&
		len(r.XLog.MainData) == 8 && binary.LittleEndian.Uint64(r.XLog.MainData) == start
}

// EncodeBackupEndPG builds the RM_XLOG XLOG_BACKUP_END record
// do_pg_backup_stop writes on a primary: its main data is the backup's start
// point (an XLogRecPtr). Recovery from the backup is consistent once it
// replays this record (xlog_redo's backupStartPoint check).
func EncodeBackupEndPG(startLSN uint64) ([]byte, error) {
	main := make([]byte, 8)
	binary.LittleEndian.PutUint64(main, startLSN)
	return framedAssemble(RmgrXLog, xlogXLogBackupEnd, 0, main, nil)
}

// BackupHistoryFileName is BackupHistoryFileName (xlog_internal.h): the
// backup history file pg_backup_stop writes into pg_wal,
// "<tli><log><seg>.<offset>.backup" for the segment holding startLSN.
func BackupHistoryFileName(tli uint32, startLSN uint64, segSize int64) string {
	segNo := startLSN / uint64(segSize)
	return fmt.Sprintf("%s.%08X.backup", XLogFileName(tli, segNo, segSize), uint32(startLSN%uint64(segSize)))
}
