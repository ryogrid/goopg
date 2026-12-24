package postmaster

// Unit coverage for CREATE ROLE/USER/GROUP's reserved-"pg_"-prefix rejection
// (M0119-0004-ACLHEAP follow-up): CreateRole (postgres/src/backend/commands/
// user.c) calls IsReservedName before it even opens pg_authid, so `CREATE
// ROLE pg_x` fails with 42939 regardless of whether pg_x already exists.
// Until this loop, runRoleDDL's "create role "/"create user "/
// "create group " branch only ever accepted names — the RENAME TO path
// (role_ddl_rename_test.go) already had this check via isReservedRoleName,
// but CREATE never called it.

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

func TestCreateRoleRejectsReservedPgPrefix(t *testing.T) {
	cases := []struct {
		sql string
	}{
		{"CREATE ROLE pg_custom"},
		{"CREATE USER pg_custom"},
		{"CREATE GROUP pg_custom"},
		{"CREATE ROLE PG_CUSTOM"}, // case-insensitive, matches IsReservedName's pg_strncasecmp
	}
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			s := newTestRoleServer()
			err := s.runRoleDDL(tc.sql, "postgres", nil)
			if err == nil {
				t.Fatalf("%s: expected a reserved-name error", tc.sql)
			}
			if got := roleErrorSQLState(err); got != errcodes.ReservedName {
				t.Errorf("%s: SQLSTATE = %q, want %q (err=%v)", tc.sql, got, errcodes.ReservedName, err)
			}
			if s.cfg.Catalog.(*catalog.InMemory).HasRole("pg_custom") {
				t.Errorf("%s: role must not be registered after rejection", tc.sql)
			}
			var re *roleError
			if want := "Role names starting with \"pg_\" are reserved."; !errors.As(err, &re) || re.detail != want {
				t.Errorf("%s: %+v, want detail %q", tc.sql, err, want)
			}
		})
	}
}

func TestCreateRoleAllowsNonReservedName(t *testing.T) {
	s := newTestRoleServer()
	err := s.runRoleDDL("CREATE ROLE alice LOGIN", "postgres", nil)
	if err != nil {
		t.Fatalf("CREATE ROLE alice: %v", err)
	}
	if !s.cfg.Catalog.(*catalog.InMemory).HasRole("alice") {
		t.Fatal("alice should be registered after a successful CREATE ROLE")
	}
	im := s.cfg.Catalog.(*catalog.InMemory)
	if !im.RoleExists("alice") {
		t.Fatal("alice should be registered in the catalog too")
	}
}
