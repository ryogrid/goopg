package postmaster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

// createdb's STRATEGY / TABLESPACE options (dbcommands.c). goopg accepted any
// STRATEGY value and any tablespace name silently. M0149-0030b slice 1.
func TestCreateDatabaseStrategyAndTablespaceOptions(t *testing.T) {
	for _, tc := range []struct {
		sql      string
		fileCopy bool
		bad      string
	}{
		{"CREATE DATABASE d", false, ""},
		{"CREATE DATABASE d STRATEGY = wal_log", false, ""},
		{"CREATE DATABASE d WITH STRATEGY FILE_COPY TEMPLATE template0;", true, ""},
		{"CREATE DATABASE d STRATEGY = 'File_Copy'", true, ""},
		{"CREATE DATABASE strategy_db", false, ""}, // a name, not the option
		{"CREATE DATABASE d STRATEGY = foo", false, `invalid create database strategy "foo"`},
	} {
		fc, err := createDatabaseFileCopy(tc.sql)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%s: %v", tc.sql, err)
		case tc.bad != "":
			var de *databaseDDLError
			if !errors.As(err, &de) || de.msg != tc.bad || string(de.code) != "22023" || de.hint == "" {
				t.Errorf("%s: err = %v, want 22023 %q with a hint", tc.sql, err, tc.bad)
			}
		case fc != tc.fileCopy:
			t.Errorf("%s: file_copy = %v, want %v", tc.sql, fc, tc.fileCopy)
		}
	}
	for sql, want := range map[string]string{
		"CREATE DATABASE d TABLESPACE ts1":       "ts1",
		`CREATE DATABASE d WITH TABLESPACE "Ts"`: "Ts",
		"CREATE DATABASE tablespace_db":          "",
	} {
		got, ok := createDatabaseOptionValue(sql, createDatabaseTablespaceRe)
		if got != want || ok != (want != "") {
			t.Errorf("%s: tablespace = %q (%v), want %q", sql, got, ok, want)
		}
	}
}

// TestCreateDatabaseFileCopy: STRATEGY=FILE_COPY copies the template's
// directory (CreateDatabaseUsingFileCopy) and the database is usable at once
// and after a restart. The WAL record itself (CREATE_FILE_COPY copy dir
// 1663/1 to 1663/<oid>) is checked by pg_waldump in the 033 port's run.
// M0149-0030b slice 2.
func TestCreateDatabaseFileCopy(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s1 := startDBIDRestartServer(t, dir)
	pg := s1.open(t, "postgres")
	if _, err := pg.ExecContext(ctx, "CREATE DATABASE fc STRATEGY = file_copy"); err != nil {
		pg.Close()
		s1.close(t)
		t.Fatalf("CREATE DATABASE … FILE_COPY: %v", err)
	}
	pg.Close()
	db := s1.open(t, "fc")
	for _, q := range []string{"CREATE TABLE t (a int)", "INSERT INTO t VALUES (7)"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			db.Close()
			s1.close(t)
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	s1.close(t)

	s2 := startDBIDRestartServer(t, dir)
	defer s2.close(t)
	db = s2.open(t, "fc")
	defer db.Close()
	var a int
	if err := db.QueryRowContext(ctx, "SELECT a FROM t").Scan(&a); err != nil || a != 7 {
		t.Fatalf("after restart: a = %d, err = %v; want 7", a, err)
	}
}

// CREATE DATABASE … TABLESPACE ts STRATEGY=FILE_COPY places the database
// under pg_tblspc/<ts>/<version>/<db> (GetDatabasePath); its relations
// with reltablespace 0 live there, dattablespace names ts across a
// restart, DROP TABLESPACE refuses while it is there, ALTER DATABASE …
// SET TABLESPACE moves it (movedb), and DROP DATABASE removes it.
// M0149-0030a.
func TestCreateDatabaseInTablespace(t *testing.T) {
	t.Cleanup(storage.ResetDatabaseTablespaces)
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s1 := startDBIDRestartServer(t, dir)
	pg := s1.open(t, "postgres")
	conn, err := pg.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mustExec := func(c interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, q string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(conn, "SET allow_in_place_tablespaces = on")
	mustExec(conn, "CREATE TABLESPACE ts LOCATION ''")
	mustExec(conn, "CREATE DATABASE tsdb WITH TABLESPACE ts STRATEGY = FILE_COPY")
	var spc, dbOid, datSpc uint32
	if err := conn.QueryRowContext(ctx, "SELECT oid FROM pg_tablespace WHERE spcname = 'ts'").Scan(&spc); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT oid, dattablespace FROM pg_database WHERE datname = 'tsdb'").Scan(&dbOid, &datSpc); err != nil {
		t.Fatal(err)
	}
	if datSpc != spc {
		t.Fatalf("dattablespace = %d, want %d", datSpc, spc)
	}
	tsDir := filepath.Join(dir, "pg_tblspc", fmt.Sprint(spc), misc.TablespaceVersionDirectory, fmt.Sprint(dbOid))
	baseDir := filepath.Join(dir, "base", fmt.Sprint(dbOid))
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if !exists(filepath.Join(tsDir, "PG_VERSION")) || exists(baseDir) {
		t.Fatalf("after CREATE: %s present=%v, %s present=%v", tsDir, exists(tsDir), baseDir, exists(baseDir))
	}

	db := s1.open(t, "tsdb")
	mustExec(db, "CREATE TABLE t (a int)")
	mustExec(db, "INSERT INTO t VALUES (7)")
	// pg_relation_filepath is NULL for user tables outside the default
	// database (filed separately); look for the relation file itself.
	var relOid uint32
	if err := db.QueryRowContext(ctx, "SELECT 't'::regclass::oid").Scan(&relOid); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(tsDir, fmt.Sprint(relOid))) {
		t.Fatalf("table t (%d) has no file under %s", relOid, tsDir)
	}
	db.Close()

	if _, err := conn.ExecContext(ctx, "DROP TABLESPACE ts"); err == nil || !strings.Contains(err.Error(), `tablespace "ts" is not empty`) {
		t.Fatalf("DROP TABLESPACE with a database in it: err = %v", err)
	}
	// movedb: out to pg_default and back.
	mustExec(conn, "ALTER DATABASE tsdb SET TABLESPACE pg_default")
	if !exists(filepath.Join(baseDir, "PG_VERSION")) || exists(tsDir) {
		t.Fatalf("after move to pg_default: %s present=%v, %s present=%v", baseDir, exists(baseDir), tsDir, exists(tsDir))
	}
	if err := conn.QueryRowContext(ctx, "SELECT dattablespace FROM pg_database WHERE datname = 'tsdb'").Scan(&datSpc); err != nil || datSpc != 1663 {
		t.Fatalf("dattablespace after move = %d, err = %v; want 1663", datSpc, err)
	}
	mustExec(conn, "ALTER DATABASE tsdb SET TABLESPACE ts")
	if _, err := conn.ExecContext(ctx, "ALTER DATABASE postgres SET TABLESPACE ts"); err == nil || !strings.Contains(err.Error(), "cannot change the tablespace of the currently open database") {
		t.Fatalf("moving the current database: err = %v", err)
	}
	conn.Close()
	pg.Close()
	s1.close(t)

	s2 := startDBIDRestartServer(t, dir)
	defer s2.close(t)
	db = s2.open(t, "tsdb")
	var a int
	if err := db.QueryRowContext(ctx, "SELECT a FROM t").Scan(&a); err != nil || a != 7 {
		t.Fatalf("after restart: a = %d, err = %v; want 7", a, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT dattablespace FROM pg_database WHERE datname = 'tsdb'").Scan(&datSpc); err != nil || datSpc != spc {
		t.Fatalf("dattablespace after restart = %d, err = %v; want %d", datSpc, err, spc)
	}
	db.Close()
	pg = s2.open(t, "postgres")
	defer pg.Close()
	mustExec(pg, "DROP DATABASE tsdb")
	if exists(tsDir) {
		t.Fatalf("%s survives DROP DATABASE", tsDir)
	}
	mustExec(pg, "DROP TABLESPACE ts")
}
