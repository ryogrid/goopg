//go:build linux

package storage

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/goopg/goopg/internal/storage/file"
)

// syncFileRangeHint issues a real sync_file_range(2) write-behind hint over
// nbytes from offset (nbytes 0: to the end of the file). SYNC_FILE_RANGE_WRITE alone (no _WAIT_BEFORE/_AFTER)
// matches upstream's pg_flush_data: start writeback asynchronously, don't
// block waiting for it and don't guarantee durability (fsync still owns
// that). ENOSYS/EINVAL (e.g. an unsupported filesystem) is reported as
// ErrWritebackUnsupported so callers don't count a writeback that didn't
// really happen.
func syncFileRangeHint(f *os.File, offset, nbytes int64) error {
	if !file.FsyncEnabled() {
		return nil // pg_flush_data: it only makes a later fsync cheaper
	}
	err := unix.SyncFileRange(int(f.Fd()), offset, nbytes, unix.SYNC_FILE_RANGE_WRITE)
	if err == unix.ENOSYS || err == unix.EINVAL {
		return ErrWritebackUnsupported
	}
	return err
}
