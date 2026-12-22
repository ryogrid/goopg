// Package fileperm is PostgreSQL's src/common/file_perm.c: the
// process-wide modes for newly created files and directories under the
// data directory.
//
// PG creates every file at pg_file_create_mode and every directory at
// pg_dir_create_mode. Both start at owner-only (0600 / 0700). When
// checkDataDir finds the data directory group-readable (0750), it calls
// SetDataDirectoryCreatePerm and both widen to the group modes (0640 /
// 0750). goopg's server-side creators read File() and Dir() instead of a
// literal 0o600 / 0o700, so a cluster with group access stays
// group-readable as files are added (pg_ctl/t/001_start_stop.pl's
// check_mode_recursive($data, 0750, 0640)).
//
// This is a leaf package (no goopg imports), so storage, transam, the
// executor and initdb can all use it.
package fileperm

import (
	"os"
	"sync/atomic"
)

// The modes from src/include/common/file_perm.h.
const (
	DirModeOwner  os.FileMode = 0o700 // PG_DIR_MODE_OWNER
	DirModeGroup  os.FileMode = 0o750 // PG_DIR_MODE_GROUP
	FileModeOwner os.FileMode = 0o600 // PG_FILE_MODE_OWNER
	FileModeGroup os.FileMode = 0o640 // PG_FILE_MODE_GROUP
	ModeMaskOwner os.FileMode = 0o077 // PG_MODE_MASK_OWNER
	ModeMaskGroup os.FileMode = 0o027 // PG_MODE_MASK_GROUP
)

// group is true once SetDataDirectoryCreatePerm has seen a group-readable
// data directory. It is atomic because backends create files concurrently.
var group atomic.Bool

// SetDataDirectoryCreatePerm is file_perm.c's SetDataDirectoryCreatePerm.
// If dataDirMode has every PG_DIR_MODE_GROUP bit, the group modes apply;
// otherwise the owner modes apply.
func SetDataDirectoryCreatePerm(dataDirMode os.FileMode) {
	group.Store(dataDirMode.Perm()&DirModeGroup == DirModeGroup)
}

// GetDataDirectoryCreatePerm is the frontend GetDataDirectoryCreatePerm.
// It stats dataDir and sets the modes from its permissions. It returns
// false if the directory cannot be stat'ed; the caller reports the error.
func GetDataDirectoryCreatePerm(dataDir string) bool {
	st, err := os.Stat(dataDir)
	if err != nil {
		return false
	}
	SetDataDirectoryCreatePerm(st.Mode())
	return true
}

// File is pg_file_create_mode.
func File() os.FileMode {
	if group.Load() {
		return FileModeGroup
	}
	return FileModeOwner
}

// Dir is pg_dir_create_mode.
func Dir() os.FileMode {
	if group.Load() {
		return DirModeGroup
	}
	return DirModeOwner
}

// ModeMask is pg_mode_mask, the umask PostmasterMain installs.
func ModeMask() os.FileMode {
	if group.Load() {
		return ModeMaskGroup
	}
	return ModeMaskOwner
}
