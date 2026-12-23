package executor

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// foreignStep is one statement of a script: as is the role that runs it ("" for
// the bootstrap superuser), want "" for success or "SQLSTATE: message".
type foreignStep struct{ as, sql, want string }

func runForeignScript(t *testing.T, ctx *Context, steps []foreignStep) {
	t.Helper()
	for _, s := range steps {
		ctx.NonSuperuserRole, ctx.SessionUser = s.as, s.as
		err := runDDL(t, ctx, s.sql)
		got := ""
		var ee *ExecError
		if errors.As(err, &ee) {
			got = ee.Code + ": " + ee.Message
		} else if err != nil {
			got = err.Error()
		}
		if got != s.want {
			t.Errorf("%s> %s\n got %q\nwant %q", s.as, s.sql, got, s.want)
		}
	}
	ctx.NonSuperuserRole, ctx.SessionUser = "", ""
}

func foreignFixture(t *testing.T) (*Context, *catalog.InMemory) {
	t.Helper()
	ctx, cat, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	im := cat.(*catalog.InMemory)
	for _, r := range []string{"alice", "bob", "carol", "root2"} {
		im.RegisterRole(r)
	}
	im.SetRoleAttrs("root2", catalog.RoleAttrs{Superuser: true})
	allowCreateInPublic(t, ctx)
	return ctx, im
}

func grantUsage(t *testing.T, ctx *Context, what, role string) {
	t.Helper()
	if err := runDDL(t, ctx, "GRANT USAGE ON "+what+" TO "+role); err != nil {
		t.Fatal(err)
	}
}

// TestForeignDDLErrors walks through foreigncmds.c's checks.
func TestForeignDDLErrors(t *testing.T) {
	ctx, im := foreignFixture(t)
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE FOREIGN DATA WRAPPER w OPTIONS (a '1', a '2')`, `42710: option "a" provided more than once`},
		{"", `CREATE FOREIGN DATA WRAPPER w OPTIONS ("a=b" '1')`, `22023: invalid option name "a=b": must not contain "="`},
		{"", `CREATE FOREIGN DATA WRAPPER w HANDLER nope`, `42883: function nope() does not exist`},
		{"", `CREATE FOREIGN DATA WRAPPER w VALIDATOR nope`, `42883: function nope(text[], oid) does not exist`},
		{"", `CREATE FOREIGN DATA WRAPPER w NO HANDLER NO HANDLER`, `42601: conflicting or redundant options`},
		{"", `CREATE FOREIGN DATA WRAPPER w OPTIONS (a '1')`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER w`, `42710: foreign-data wrapper "w" already exists`},
		{"alice", `ALTER FOREIGN DATA WRAPPER nope NO HANDLER`, `42501: permission denied to alter foreign-data wrapper "nope"`},
		{"", `ALTER FOREIGN DATA WRAPPER nope NO HANDLER`, `42704: foreign-data wrapper "nope" does not exist`},
		{"", `ALTER FOREIGN DATA WRAPPER w OPTIONS (SET b '1')`, `42704: option "b" not found`},
		{"", `ALTER FOREIGN DATA WRAPPER w OPTIONS (DROP a, ADD a '3', SET a '')`, ``},

		{"", `CREATE SERVER s FOREIGN DATA WRAPPER nope`, `42704: foreign-data wrapper "nope" does not exist`},
		{"alice", `CREATE SERVER s FOREIGN DATA WRAPPER w`, `42501: permission denied for foreign-data wrapper w`},
		{"", `CREATE SERVER s TYPE 't' VERSION '1' FOREIGN DATA WRAPPER w OPTIONS (h 'x')`, ``},
		{"", `CREATE SERVER s FOREIGN DATA WRAPPER nope`, `42710: server "s" already exists`},
		{"", `CREATE SERVER IF NOT EXISTS s FOREIGN DATA WRAPPER nope`, ``},
		{"", `ALTER SERVER nope VERSION '1'`, `42704: server "nope" does not exist`},
		{"alice", `ALTER SERVER s VERSION '2'`, `42501: must be owner of foreign server s`},
		{"", `ALTER SERVER s OPTIONS (ADD h 'y')`, `42710: option "h" provided more than once`},
		{"", `ALTER SERVER s VERSION '2' OPTIONS (SET h 'y', p '5')`, ``},

		{"", `CREATE USER MAPPING FOR nobody SERVER nope`, `42704: role "nobody" does not exist`},
		{"", `CREATE USER MAPPING FOR alice SERVER nope`, `42704: server "nope" does not exist`},
		{"alice", `CREATE USER MAPPING FOR alice SERVER s`, `42501: permission denied for foreign server s`},
		{"alice", `CREATE USER MAPPING FOR bob SERVER s`, `42501: must be owner of foreign server s`},
		{"", `CREATE USER MAPPING FOR alice SERVER s OPTIONS (user 'a')`, ``},
		{"", `CREATE USER MAPPING FOR PUBLIC SERVER s`, ``},
		{"", `CREATE USER MAPPING FOR alice SERVER s`, `42710: user mapping for "alice" already exists for server "s"`},
		{"", `CREATE USER MAPPING FOR PUBLIC SERVER s`, `42710: user mapping for "public" already exists for server "s"`},
		{"", `CREATE USER MAPPING IF NOT EXISTS FOR alice SERVER s`, ``},
		{"", `ALTER USER MAPPING FOR bob SERVER s OPTIONS (user 'b')`, `42704: user mapping for "bob" does not exist for server "s"`},
		{"alice", `ALTER USER MAPPING FOR alice SERVER s OPTIONS (SET user 'b')`, `42501: permission denied for foreign server s`},
		{"", `ALTER USER MAPPING FOR alice SERVER s OPTIONS (SET user 'b', password 'p')`, ``},
		{"", `DROP USER MAPPING FOR bob SERVER s`, `42704: user mapping for "bob" does not exist for server "s"`},
		{"", `DROP USER MAPPING IF EXISTS FOR bob SERVER s`, ``},
		{"", `DROP USER MAPPING IF EXISTS FOR nobody SERVER s`, ``},
		{"", `DROP USER MAPPING IF EXISTS FOR bob SERVER nope`, ``},
		{"", `DROP USER MAPPING FOR PUBLIC SERVER s`, ``},

		{"", `CREATE FOREIGN TABLE ft (a int) SERVER nope`, `42704: server "nope" does not exist`},
		{"alice", `CREATE FOREIGN TABLE ft (a int) SERVER s`, `42501: permission denied for foreign server s`},
		{"", `CREATE FOREIGN TABLE ft (a int OPTIONS (x '1', x '2')) SERVER s`, `42710: option "x" provided more than once`},
		{"", `CREATE FOREIGN TABLE ft (a int OPTIONS (x '1')) SERVER s OPTIONS (y '2')`, ``},
		{"", `ALTER FOREIGN TABLE ft OPTIONS (ADD y '3')`, `42710: option "y" provided more than once`},
		{"", `ALTER FOREIGN TABLE ft ALTER COLUMN a OPTIONS (DROP z)`, `42704: option "z" not found`},

		{"", `IMPORT FOREIGN SCHEMA r FROM SERVER nope INTO public`, `42704: server "nope" does not exist`},
		{"", `IMPORT FOREIGN SCHEMA r FROM SERVER s INTO nope`, `3F000: schema "nope" does not exist`},
		{"", `IMPORT FOREIGN SCHEMA r FROM SERVER s INTO public`, `55000: foreign-data wrapper "w" has no handler`},
	})
	if f, _ := im.LookupForeignDataWrapper("w"); !slices.Equal(f.Options, []string{"a="}) {
		t.Errorf("wrapper options %q", f.Options)
	}
	s, _ := im.LookupForeignServer("s")
	if !slices.Equal(s.Options, []string{"h=y", "p=5"}) || *s.Type != "t" || *s.Version != "2" {
		t.Errorf("server %+v", s)
	}
	alice, _ := im.RoleOID("alice")
	if ms := im.ListUserMappings(); len(ms) != 1 || ms[0].UserOID != alice || !slices.Equal(ms[0].Options, []string{"user=b", "password=p"}) {
		t.Errorf("mappings %+v", ms)
	}
	var notices []string
	for _, n := range ctx.NoticesWithDetail {
		notices = append(notices, n.Message)
	}
	notices = append(notices, ctx.Notices...)
	for _, want := range []string{
		`server "s" already exists, skipping`,
		`user mapping for "alice" already exists for server "s", skipping`,
		`user mapping for "bob" does not exist for server "s", skipping`,
		`role "nobody" does not exist, skipping`,
		`server "nope" does not exist, skipping`,
	} {
		if !slices.Contains(notices, want) {
			t.Errorf("no NOTICE %q in %q", want, notices)
		}
	}
	// ALTER SERVER ... VERSION NULL
	runForeignScript(t, ctx, []foreignStep{{"", `ALTER SERVER s VERSION NULL`, ``}})
	if s, _ := im.LookupForeignServer("s"); s.Version != nil {
		t.Errorf("version %q", *s.Version)
	}
}

func TestForeignDDLRenameAndOwner(t *testing.T) {
	ctx, im := foreignFixture(t)
	mustCreateFDW(t, ctx, "w")
	grantUsage(t, ctx, "FOREIGN DATA WRAPPER w", "alice")
	runForeignScript(t, ctx, []foreignStep{
		{"alice", `CREATE SERVER s FOREIGN DATA WRAPPER w`, ``},
		{"alice", `CREATE SERVER s2 FOREIGN DATA WRAPPER w`, ``},
		{"alice", `CREATE USER MAPPING FOR bob SERVER s`, ``}, // the owner may map others
		{"alice", `CREATE FOREIGN TABLE ft (a int) SERVER s`, ``},

		{"bob", `ALTER SERVER s RENAME TO x`, `42501: must be owner of foreign server s`},
		{"alice", `ALTER SERVER nope RENAME TO x`, `42704: server "nope" does not exist`},
		{"alice", `ALTER SERVER s RENAME TO s2`, `42710: server "s2" already exists`},
		{"alice", `ALTER SERVER s RENAME TO x`, ``},
		{"alice", `DROP USER MAPPING FOR bob SERVER x`, ``},

		{"alice", `ALTER SERVER x OWNER TO nobody`, `42704: role "nobody" does not exist`},
		{"bob", `ALTER SERVER x OWNER TO alice`, ``}, // no change, so no check
		{"bob", `ALTER SERVER x OWNER TO bob`, `42501: must be owner of foreign server x`},
		{"alice", `ALTER SERVER x OWNER TO bob`, `42501: must be able to SET ROLE "bob"`},
		{"", `ALTER SERVER x OWNER TO bob`, ``}, // a superuser needs no USAGE of bob's
		{"alice", `ALTER SERVER x VERSION '1'`, `42501: must be owner of foreign server x`},
		{"bob", `ALTER SERVER x VERSION '1'`, ``},

		{"alice", `ALTER FOREIGN DATA WRAPPER w RENAME TO w2`, `42501: must be owner of foreign-data wrapper w`},
		{"", `ALTER FOREIGN DATA WRAPPER w RENAME TO w2`, ``},
		{"alice", `ALTER FOREIGN DATA WRAPPER w2 OWNER TO alice`, `42501: permission denied to change owner of foreign-data wrapper "w2"`},
		{"", `ALTER FOREIGN DATA WRAPPER w2 OWNER TO alice`, `42501: permission denied to change owner of foreign-data wrapper "w2"`},
		{"", `ALTER FOREIGN DATA WRAPPER w2 OWNER TO root2`, ``},
	})
	if s, ok := im.LookupForeignServer("x"); !ok || s.FdwName != "w2" {
		t.Errorf("server %+v", s)
	}
	if len(im.ListForeignTables("x")) != 1 {
		t.Errorf("the foreign table lost its server")
	}
	if w, _ := im.LookupForeignDataWrapper("w2"); im.RoleNameForOID(w.Owner) != "root2" {
		t.Errorf("wrapper owner %d", w.Owner)
	}
}

// TestUserMappingRoleSpec: every keyword maps the role it stands for, and a
// mapping made with one is found by the name.
func TestUserMappingRoleSpec(t *testing.T) {
	ctx, im := foreignFixture(t)
	mustCreateFDW(t, ctx, "w")
	grantUsage(t, ctx, "FOREIGN DATA WRAPPER w", "alice")
	runForeignScript(t, ctx, []foreignStep{{"alice", `CREATE SERVER s FOREIGN DATA WRAPPER w`, ``}})
	alice, _ := im.RoleOID("alice")
	for _, spec := range []string{"CURRENT_USER", "SESSION_USER", "CURRENT_ROLE", "USER", "alice"} {
		runForeignScript(t, ctx, []foreignStep{{"alice", "CREATE USER MAPPING FOR " + spec + " SERVER s", ""}})
		if _, ok := im.LookupUserMapping(alice, "s"); !ok {
			t.Errorf("%s: mappings %+v", spec, im.ListUserMappings())
		}
		runForeignScript(t, ctx, []foreignStep{{"alice", "DROP USER MAPPING FOR alice SERVER s", ""}})
	}
	// SESSION_USER is not the current user under SET ROLE.
	ctx.SessionUser, ctx.NonSuperuserRole, ctx.SetRoleIsActive = "bob", "alice", true
	if err := runDDL(t, ctx, "CREATE USER MAPPING FOR SESSION_USER SERVER s"); err != nil {
		t.Fatal(err)
	}
	bob, _ := im.RoleOID("bob")
	if _, ok := im.LookupUserMapping(bob, "s"); !ok {
		t.Errorf("mappings %+v", im.ListUserMappings())
	}
}

// TestForeignFunctionLookup: handler and validator are found in the current
// database, through the search path.
func TestForeignFunctionLookup(t *testing.T) {
	ctx, _ := foreignFixture(t)
	ctx.CurrentDatabaseOid = 8802
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE FUNCTION h() RETURNS fdw_handler LANGUAGE c AS 'x'`, ``},
		{"", `CREATE FUNCTION bad() RETURNS int LANGUAGE sql AS 'select 1'`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER w HANDLER h`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER w2 HANDLER bad`, `42809: function bad must return type fdw_handler`},
		{"", `CREATE FOREIGN DATA WRAPPER w2 HANDLER nope.h`, `42883: function nope.h() does not exist`},
	})
	ctx.GetSetting = func(name string) (string, bool) { return "other", name == "search_path" }
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE FOREIGN DATA WRAPPER w2 HANDLER h`, `42883: function h() does not exist`},
		{"", `CREATE FOREIGN DATA WRAPPER w2 HANDLER public.h`, ``},
	})
	ctx.WarningsWithHint = nil
	runForeignScript(t, ctx, []foreignStep{{"", `ALTER FOREIGN DATA WRAPPER w2 NO HANDLER NO VALIDATOR`, ``}})
	if ws := ctx.TakeWarningsWithHint(); len(ws) != 1 || ws[0].Code != "01000" || !strings.Contains(ws[0].Message, "changing the foreign-data wrapper handler") {
		t.Errorf("warnings %+v", ws)
	}
}
