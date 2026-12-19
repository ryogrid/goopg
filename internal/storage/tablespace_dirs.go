package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TablespaceDirError is a create_tablespace_directories failure with PG's
// SQLSTATE, for the executor to raise verbatim.
type TablespaceDirError struct {
	Code    string
	Message string
	Hint    string
}

func (e *TablespaceDirError) Error() string { return e.Message }

// CreateTablespaceDirectories ports create_tablespace_directories
// (commands/tablespace.c). An in-place tablespace (empty location) is a real
// directory pg_tblspc/<oid>. An external one is a symlink pg_tblspc/<oid> ->
// location, as PG makes it. In both cases the relation files live under the
// version subdirectory PG_<major>_<catversion>, which is created here. Relation
// paths (pg_tblspc/<oid>/<version>/<db>/<relfilenode>) therefore resolve
// through the symlink unchanged.
//
// In recovery (tblspc_redo) a version directory left by an earlier attempt is
// reused and an existing link is replaced, as PG does. M0149-0003.
func CreateTablespaceDirectories(dataDir string, oid uint32, location string, inRecovery bool) error {
	linkloc := filepath.Join(dataDir, "pg_tblspc", strconv.FormatUint(uint64(oid), 10))
	inPlace := location == ""
	if inPlace {
		// In-place: pg_tblspc/<oid> is the tablespace directory itself.
		if err := os.MkdirAll(linkloc, fileperm.Dir()); err != nil {
			return fmt.Errorf("could not create directory %q: %w", linkloc, err)
		}
		location = linkloc
	}
	versionDir := filepath.Join(location, misc.TablespaceVersionDirectory)

	// Attempt to coerce target directory to safe permissions. If this
	// fails, it doesn't exist or has the wrong owner.
	if err := os.Chmod(location, fileperm.Dir()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			e := &TablespaceDirError{Code: "58P01", Message: fmt.Sprintf("directory %q does not exist", location)}
			if inRecovery {
				e.Hint = "Create this directory for the tablespace before restarting the server."
			}
			return e
		}
		return &TablespaceDirError{Code: "58030", Message: fmt.Sprintf("could not set permissions on directory %q: %v", location, err)}
	}

	// The creation of the version directory prevents more than one
	// tablespace in a single location.
	if st, err := os.Lstat(versionDir); err == nil {
		if !inRecovery {
			return &TablespaceDirError{Code: "55006", Message: fmt.Sprintf("directory %q already in use as a tablespace", versionDir)}
		}
		if !st.IsDir() {
			return &TablespaceDirError{Code: "58030", Message: fmt.Sprintf("%q exists but is not a directory", versionDir)}
		}
	} else if err := os.Mkdir(versionDir, fileperm.Dir()); err != nil {
		return &TablespaceDirError{Code: "58030", Message: fmt.Sprintf("could not create directory %q: %v", versionDir, err)}
	}

	if inPlace {
		return nil
	}
	// In recovery, remove an old symlink, in case it points to the wrong place.
	if inRecovery {
		if st, err := os.Lstat(linkloc); err == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(linkloc)
			} else if st.IsDir() {
				_ = os.RemoveAll(linkloc)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(linkloc), fileperm.Dir()); err != nil {
		return fmt.Errorf("could not create directory %q: %w", filepath.Dir(linkloc), err)
	}
	if err := os.Symlink(location, linkloc); err != nil {
		return &TablespaceDirError{Code: "58030", Message: fmt.Sprintf("could not create symbolic link %q: %v", linkloc, err)}
	}
	return nil
}

// DestroyTablespaceDirectories is destroy_tablespace_directories
// (commands/tablespace.c) for an empty tablespace: it removes the version
// directory and pg_tblspc/<oid>. For an external tablespace the latter is the
// symlink, and the location directory itself stays, as in PG.
func DestroyTablespaceDirectories(dataDir string, oid uint32) error {
	linkloc := filepath.Join(dataDir, "pg_tblspc", strconv.FormatUint(uint64(oid), 10))
	st, err := os.Lstat(linkloc)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(linkloc)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(target, misc.TablespaceVersionDirectory)); err != nil {
			return err
		}
		return os.Remove(linkloc)
	}
	return os.RemoveAll(linkloc)
}

// DestroyTablespaceDirectoriesRedo is destroy_tablespace_directories with
// redo = true, as tblspc_redo calls it for XLOG_TBLSPC_DROP: every
// subdirectory of the version directory is removed only if it is empty, then
// the version directory and pg_tblspc/<oid>. A DROP TABLESPACE is WAL-logged
// only once the tablespace holds no permanent files, so what can still be
// there on a standby is temp files — a standby backend's pgsql_tmp. It
// reports false while anything could not be removed: tblspc_redo then
// resolves the conflict with the backends using the tablespace
// (ResolveRecoveryConflictWithTablespace) and tries again. M0149-0031d.
func DestroyTablespaceDirectoriesRedo(dataDir string, oid uint32) bool {
	linkloc := filepath.Join(dataDir, "pg_tblspc", strconv.FormatUint(uint64(oid), 10))
	st, err := os.Lstat(linkloc)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	base := linkloc
	if st.Mode()&os.ModeSymlink != 0 {
		if base, err = os.Readlink(linkloc); err != nil {
			return false
		}
	}
	versionDir := filepath.Join(base, misc.TablespaceVersionDirectory)
	entries, err := os.ReadDir(versionDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err == nil {
		for _, e := range entries {
			// rmdir: a non-empty directory (a database directory, or a
			// backend's pgsql_tmp still holding temp files) stays.
			_ = os.Remove(filepath.Join(versionDir, e.Name()))
		}
		if err := os.Remove(versionDir); err != nil {
			return false
		}
	}
	// remove_symlink: the symlink — or, for an in-place tablespace, the
	// directory (TablespaceCreateDbspace during replay).
	_ = os.Remove(linkloc)
	return true
}
