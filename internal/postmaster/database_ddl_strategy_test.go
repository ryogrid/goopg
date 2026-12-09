package postmaster

import (
	"context"
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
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
