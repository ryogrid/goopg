package file

import (
	"os"
	"sync/atomic"
)

// fsyncOff is fd.c's enableFsync, inverted: a process that sets nothing
// (initdb, tests) syncs.
var fsyncOff atomic.Bool

// SetFsync installs the fsync setting. It is PGC_SIGHUP, so a reload may
// call this again.
func SetFsync(on bool) { fsyncOff.Store(!on) }

// FsyncEnabled reports whether files are synced at all.
func FsyncEnabled() bool { return !fsyncOff.Load() }

// Sync is pg_fsync: it forces f to disk, and with fsync = off it does
// nothing. Every sync the server makes goes through it. On a host whose disk
// is busy one fsync takes many seconds, so a server that was told not to sync
// must not wait for one.
func Sync(f *os.File) error {
	if fsyncOff.Load() {
		return nil
	}
	return f.Sync()
}
