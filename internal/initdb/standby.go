// Standby-mode detection for streaming replication.
//
// PostgreSQL signals standby intent via two trigger files in the
// data directory: `standby.signal` for hot-standby (continuous
// replay + read-only queries) and `recovery.signal` for one-shot
// archive recovery. v0 supports the `standby.signal` flavour;
// `recovery.signal` is documented but unimplemented.
//
// The presence of either file is checked at startup. When
// `standby.signal` exists, `cmd/goopg start` enters standby mode:
// it brings up the regular runtime (storage, MVCC, catalog, WAL
// writer) read-only and dials the primary identified by the
// `primary_conninfo` GUC, spawning a `WalReceiver` to drain
// incoming records.
//
// See docs/design/0005-0001-streaming-replication-architecture.md.
package initdb

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/goopg/goopg/internal/common/fileperm"
)

// StandbySignalFile is the filename inside the data directory whose
// presence flips the server into standby mode at startup. Mirrors
// upstream: postgres/src/backend/access/transam/xlogrecovery.c
// uses STANDBY_SIGNAL_FILE = "standby.signal".
const StandbySignalFile = "standby.signal"

// RecoverySignalFile triggers archive-recovery (single-pass replay
// of WAL files supplied via `restore_command`, then promote). v0
// recognises the filename for forward-compat but doesn't yet drive
// the recovery flow.
const RecoverySignalFile = "recovery.signal"

// PromoteSignalFile is the upstream-compatible trigger file used by
// `pg_ctl promote` to convert a running standby into a primary.
// Polled by the standby controller every promoteSignalPollInterval;
// presence drives Promote(). Mirrors upstream
// `postgres/src/include/access/xlog.h` PROMOTE_SIGNAL_FILE, which is
// `promote` — NOT `promote.signal` (unlike standby.signal /
// recovery.signal). pg_ctl.c do_promote writes exactly this name, so a
// different name left `pg_ctl promote` unable to promote a goopg standby.
const PromoteSignalFile = "promote"

// IsStandby reports whether `<dataDir>/standby.signal` is present.
// A missing data directory or unreadable file returns (false, nil) —
// callers reading the flag at boot want a "not standby" answer in
// the absence of a signal, not a hard error. Other I/O errors are
// surfaced.
func IsStandby(dataDir string) (bool, error) {
	if dataDir == "" {
		return false, nil
	}
	path := filepath.Join(dataDir, StandbySignalFile)
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// CreateStandbySignal touches `<dataDir>/standby.signal` so the next
// `goopg start` enters standby mode. Used by the (future)
// pg_basebackup-equivalent CLI; tests use it to exercise the
// auto-spawn path.
func CreateStandbySignal(dataDir string) error {
	path := filepath.Join(dataDir, StandbySignalFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fileperm.File())
	if err != nil {
		return err
	}
	return f.Close()
}

// RemoveStandbySignal deletes the trigger file. Called by the
// promotion path after the standby has applied all received WAL
// and is converting to primary.
func RemoveStandbySignal(dataDir string) error {
	path := filepath.Join(dataDir, StandbySignalFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// IsRecovery reports whether `<dataDir>/recovery.signal` is present.
// A missing data directory or unreadable file returns (false, nil) —
// callers reading the flag at boot want a "not in recovery" answer in
// the absence of a signal, not a hard error. Other I/O errors are
// surfaced.
func IsRecovery(dataDir string) (bool, error) {
	if dataDir == "" {
		return false, nil
	}
	path := filepath.Join(dataDir, RecoverySignalFile)
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// RemoveRecoverySignal deletes the recovery.signal trigger file.
// Called by the archive-recovery completion path after all available
// WAL has been replayed and the server promotes to primary. Safe to
// call when the file doesn't exist (no-op).
func RemoveRecoverySignal(dataDir string) error {
	path := filepath.Join(dataDir, RecoverySignalFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
