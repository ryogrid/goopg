package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// The goopg relation-size sidecar (catalog.GoopgRelStatsRelationId) is a
// goopg-private heap: PG keeps reltuples / relpages / relallvisible in
// pg_class, which goopg renders virtually. It used to live at
// base/<db>/9410, where it was the only relation file in a database
// directory with no pg_class row — the orphan recovery/t/018_wal_optimize's
// check_orphan_relfilenodes reports (and any PG tool comparing base/<db>
// against pg_class would). It now lives outside base/, in
// pg_goopg_relstats/<db>/9410; its WAL records still name the relation
// {db, 9410}, so replay and the buffer pool are unchanged. M0149-0006b.

// GoopgRelStatsRelOid is catalog.GoopgRelStatsRelationId (storage cannot
// import catalog).
const GoopgRelStatsRelOid uint32 = 9410

// goopgRelStatsTopDir is the data-directory-relative parent of the
// per-database sidecar directories.
const goopgRelStatsTopDir = "pg_goopg_relstats"

// GoopgRelStatsDir is the data-directory-relative directory holding dbOid's
// sidecar files (main fork and its _fsm / _vm forks).
func GoopgRelStatsDir(dbOid uint32) string {
	return goopgRelStatsTopDir + "/" + strconv.FormatUint(uint64(dbOid), 10)
}

func isGoopgRelStatsRel(rel RelFileNode) bool {
	return rel.RelOid == GoopgRelStatsRelOid && rel.DBOid != 0
}

// CopyGoopgRelStatsSidecar copies srcDB's sidecar files to dstDB's sidecar
// directory — the part of a database's files CREATE DATABASE ... STRATEGY
// FILE_COPY (and its redo) copies that is no longer under base/<db>. A
// database without a sidecar copies nothing.
func CopyGoopgRelStatsSidecar(dataDir string, srcDB, dstDB uint32) error {
	// ALTER DATABASE SET TABLESPACE (movedb) copies a database onto itself
	// in another tablespace; its sidecar does not move.
	if srcDB == dstDB {
		return nil
	}
	src := filepath.Join(dataDir, GoopgRelStatsDir(srcDB))
	entries, err := os.ReadDir(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dst := filepath.Join(dataDir, GoopgRelStatsDir(dstDB))
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, fileperm.Dir()); err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			return err
		}
		if err := writeFileSync(filepath.Join(dst, e.Name()), data); err != nil {
			return err
		}
	}
	return syncDir(dst)
}

// RemoveGoopgRelStatsSidecar removes dbOid's sidecar directory (DROP
// DATABASE).
func RemoveGoopgRelStatsSidecar(dataDir string, dbOid uint32) error {
	return os.RemoveAll(filepath.Join(dataDir, GoopgRelStatsDir(dbOid)))
}

// RemoveGoopgRelStatsSidecarIfDatabaseGone is the XLOG_DBASE_DROP redo
// step: the record names the tablespaces whose directories it removes,
// which for ALTER DATABASE SET TABLESPACE is only the old one. The sidecar
// goes only when no directory of the database is left in any tablespace.
func RemoveGoopgRelStatsSidecarIfDatabaseGone(dataDir string, dbOid uint32) error {
	name := strconv.FormatUint(uint64(dbOid), 10)
	if st, err := os.Stat(filepath.Join(dataDir, "base", name)); err == nil && st.IsDir() {
		return nil
	}
	if matches, _ := filepath.Glob(filepath.Join(dataDir, "pg_tblspc", "*", "*", name)); len(matches) > 0 {
		return nil
	}
	return RemoveGoopgRelStatsSidecar(dataDir, dbOid)
}

// MigrateGoopgRelStatsSidecar moves sidecar files an older goopg left in a
// database directory (base/<db>/9410[_fsm|_vm], or the database's
// directory under a tablespace) to pg_goopg_relstats/<db>/. It runs at
// startup before any relation is opened. A database that already has the
// new directory keeps it, and the stale old files are removed.
func MigrateGoopgRelStatsSidecar(dataDir string) error {
	var dbDirs []string
	if ents, err := os.ReadDir(filepath.Join(dataDir, "base")); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				dbDirs = append(dbDirs, filepath.Join(dataDir, "base", e.Name()))
			}
		}
	}
	if spcs, err := os.ReadDir(filepath.Join(dataDir, "pg_tblspc")); err == nil {
		for _, spc := range spcs {
			matches, _ := filepath.Glob(filepath.Join(dataDir, "pg_tblspc", spc.Name(), "*", "*"))
			for _, m := range matches {
				if st, err := os.Stat(m); err == nil && st.IsDir() {
					dbDirs = append(dbDirs, m)
				}
			}
		}
	}
	stem := strconv.FormatUint(uint64(GoopgRelStatsRelOid), 10)
	for _, dir := range dbDirs {
		db, err := strconv.ParseUint(filepath.Base(dir), 10, 32)
		if err != nil {
			continue
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var files []string
		for _, e := range ents {
			n := e.Name()
			if e.Type().IsRegular() && (n == stem || strings.HasPrefix(n, stem+"_")) {
				files = append(files, n)
			}
		}
		if len(files) == 0 {
			continue
		}
		dst := filepath.Join(dataDir, GoopgRelStatsDir(uint32(db)))
		_, statErr := os.Stat(filepath.Join(dst, stem))
		keepNew := statErr == nil
		if !keepNew {
			if err := os.MkdirAll(dst, fileperm.Dir()); err != nil {
				return fmt.Errorf("could not create directory %q: %w", dst, err)
			}
		}
		for _, n := range files {
			from := filepath.Join(dir, n)
			if keepNew {
				if err := os.Remove(from); err != nil {
					return err
				}
				continue
			}
			if err := os.Rename(from, filepath.Join(dst, n)); err != nil {
				return fmt.Errorf("could not move %q to %q: %w", from, dst, err)
			}
		}
		_ = syncDir(dst)
		_ = syncDir(dir)
	}
	return nil
}

func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fileperm.File())
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := file.Sync(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return file.Sync(d)
}
