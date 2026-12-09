package postmaster

import (
	"errors"
	"testing"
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
