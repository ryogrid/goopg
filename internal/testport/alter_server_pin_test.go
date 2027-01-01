package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_AlterServerUpdatesCatalogRow pins ALTER SERVER (AlterForeignServer,
// foreigncmds.c): OPTIONS (SET / ADD / DROP), VERSION, OWNER TO and RENAME TO
// change the pg_foreign_server row, and the change survives a restart.
// M0150-0035 found ALTER SERVER reporting success and leaving the row as it
// was; owner work fixed it. The expected values are PostgreSQL 18.3's.
func TestPort_AlterServerUpdatesCatalogRow(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE r1;
CREATE FOREIGN DATA WRAPPER w;
CREATE SERVER s FOREIGN DATA WRAPPER w OPTIONS (host 'h1', port '1');
ALTER SERVER s OPTIONS (SET host 'h2');
ALTER SERVER s OPTIONS (ADD dbname 'd');
ALTER SERVER s OPTIONS (DROP port);
ALTER SERVER s VERSION '2';
ALTER SERVER s OWNER TO r1;
ALTER SERVER s RENAME TO s2`)
	const q = "SELECT srvname || ' ' || srvowner::regrole || ' ' || srvversion || ' ' || srvoptions::text FROM pg_foreign_server"
	const want = "s2 r1 2 {host=h2,dbname=d}"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("pg_foreign_server: %s, want %s", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("pg_foreign_server after a restart: %s, want %s", got, want)
	}
}
