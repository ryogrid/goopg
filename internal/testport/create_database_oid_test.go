package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateDatabaseOID: CREATE DATABASE … OID = n uses n as
// pg_database.oid and base/<n> (createdb's dboid option), checks the name
// first, then refuses an OID another database has, an OID below
// FirstNormalObjectId and a non-numeric or out-of-range value with PG's
// messages; a dropped database's OID can be used again, and the OID survives
// a restart. M0150-0087 found the option ignored.
func TestPort_CreateDatabaseOID(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "createdboid")
	n.Start()

	n.SafePSQL("postgres", "CREATE DATABASE y OID = 50000")
	n.SafePSQL("postgres", "CREATE DATABASE y4 WITH OID 50005 TEMPLATE template0")
	n.SafePSQL("y", "CREATE TABLE t (a int); INSERT INTO t VALUES (1)")
	for _, c := range []struct{ q, want string }{
		{"CREATE DATABASE y2 OID = 50000", `ERROR:  database OID 50000 is already in use by database "y"`},
		{"CREATE DATABASE y OID = 50001", `ERROR:  database "y" already exists`},
		{"CREATE DATABASE y3 OID = 100", "ERROR:  OIDs less than 16384 are reserved for system objects"},
		{"CREATE DATABASE y5 OID 'abc'", "ERROR:  oid requires a numeric value"},
		{"CREATE DATABASE y6 OID = 4294967296", `ERROR:  value "4294967296" is out of range for type oid`},
	} {
		_, stderr, code := n.PSQLExit("postgres", c.q)
		if code == 0 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d, stderr %q; want %q", c.q, code, stderr, c.want)
		}
	}
	n.SafePSQL("postgres", "DROP DATABASE y4")
	n.SafePSQL("postgres", "CREATE DATABASE y4 OID = 50005")
	const q = "SELECT oid, datname FROM pg_database WHERE datname LIKE 'y%' ORDER BY 1"
	const want = "50000|y\n50005|y4"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("before restart: got %q, want %q", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("after restart: got %q, want %q", got, want)
	}
	if got := n.SafePSQL("y", "SELECT a FROM t"); got != "1" {
		t.Errorf("database y after restart: got %q", got)
	}
}

// TestPort_CreateDatabaseFoldsUnquotedName: an unquoted database name is
// folded to lower case (downcase_identifier) by CREATE, DROP, ALTER ...
// RENAME and the TEMPLATE option alike; a quoted one keeps its case.
// M0150-0091 found CREATE DATABASE FooBar making "FooBar".
func TestPort_CreateDatabaseFoldsUnquotedName(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "createdbfold")
	n.Start()

	n.SafePSQL("postgres", "CREATE DATABASE FooBar")
	n.SafePSQL("postgres", `CREATE DATABASE "QuOt"`)
	n.SafePSQL("postgres", "ALTER DATABASE FOOBAR RENAME TO BazQux")
	n.SafePSQL("postgres", "CREATE DATABASE Cpy TEMPLATE BAZQUX")
	const q = "SELECT string_agg(datname, ',' ORDER BY datname) FROM pg_database WHERE datname NOT IN ('postgres', 'template0', 'template1')"
	if got, want := n.SafePSQL("postgres", q), "QuOt,bazqux,cpy"; got != want {
		t.Errorf("databases = %q, want %q", got, want)
	}
	if got := n.SafePSQL("bazqux", "SELECT current_database()"); got != "bazqux" {
		t.Errorf("connect to bazqux: %q", got)
	}
	n.SafePSQL("postgres", "DROP DATABASE BazQux")
	n.SafePSQL("postgres", "DROP DATABASE IF EXISTS CPY")
	n.SafePSQL("postgres", `DROP DATABASE "QuOt"`)
	if got := n.SafePSQL("postgres", q); got != "" {
		t.Errorf("after DROP: %q, want none", got)
	}
}
