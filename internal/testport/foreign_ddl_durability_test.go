package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ForeignDDLDurability: what CREATE, ALTER, RENAME and OWNER TO of
// wrappers, servers, mappings and foreign tables changed is there after a
// restart, and gone after a ROLLBACK.
func TestPort_ForeignDDLDurability(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE alice; CREATE ROLE boss SUPERUSER;
CREATE FUNCTION h() RETURNS fdw_handler LANGUAGE c AS 'x', 'y';
CREATE FOREIGN DATA WRAPPER w0 OPTIONS (a '1');
CREATE SERVER s0 TYPE 'typ' VERSION '1' FOREIGN DATA WRAPPER w0 OPTIONS (host 'a, "b"', port '');
CREATE SERVER gone FOREIGN DATA WRAPPER w0;
CREATE USER MAPPING FOR alice SERVER s0 OPTIONS (password 'x');
CREATE USER MAPPING FOR PUBLIC SERVER s0;
CREATE USER MAPPING FOR boss SERVER s0;
CREATE FOREIGN TABLE ft (a int OPTIONS (n 'a, "b"')) SERVER s0 OPTIONS (t 'x');
CREATE TABLE par (a int, b int) PARTITION BY LIST (a);
CREATE FOREIGN TABLE part PARTITION OF par FOR VALUES IN (1) SERVER s0 OPTIONS (t 'p {1}');
ALTER FOREIGN TABLE ft ADD COLUMN c int OPTIONS (n 'c'), ALTER COLUMN a OPTIONS (ADD m ''), OPTIONS (SET t 'y', ADD u 'z');
ALTER FOREIGN TABLE part ALTER b OPTIONS (n 'q\r');
ALTER FOREIGN DATA WRAPPER w0 HANDLER h OPTIONS (SET a '2', b '3');
ALTER FOREIGN DATA WRAPPER w0 RENAME TO w; ALTER FOREIGN DATA WRAPPER w OWNER TO boss;
ALTER SERVER s0 VERSION '2' OPTIONS (ADD dbname 'd');
ALTER SERVER s0 RENAME TO "S"; ALTER SERVER "S" OWNER TO alice;
ALTER USER MAPPING FOR alice SERVER "S" OPTIONS (SET password 'y', "user" 'u');
DROP USER MAPPING FOR boss SERVER "S"; DROP SERVER gone;
ALTER ROLE alice RENAME TO alicia;`)
	const probe = `SELECT fdwname, fdwowner::regrole, fdwhandler::regproc, fdwoptions FROM pg_foreign_data_wrapper;
SELECT srvname, srvowner::regrole, fdwname, srvtype, srvversion, srvoptions FROM pg_foreign_server s JOIN pg_foreign_data_wrapper w ON w.oid = srvfdw;
SELECT srvname, usename, umoptions FROM pg_user_mappings ORDER BY 2;
SELECT ftrelid::regclass, srvname, ftoptions FROM pg_foreign_table JOIN pg_foreign_server s ON s.oid = ftserver ORDER BY 1;
SELECT attrelid::regclass, attname, attfdwoptions FROM pg_attribute WHERE attfdwoptions IS NOT NULL ORDER BY attrelid, attnum`
	const want = `w|boss|h|{a=2,b=3}
S|alicia|w|typ|2|{"host=a, \"b\"",port=,dbname=d}
S|alicia|{password=y,user=u}
S|public|
ft|S|{t=y,u=z}
part|S|{"t=p {1}"}
ft|a|{"n=a, \"b\"",m=}
ft|c|{n=c}
part|b|{"n=q\\r"}`
	check := func(when string) {
		t.Helper()
		if got := strings.TrimSpace(n.SafePSQL("postgres", probe)); got != want {
			t.Errorf("%s:\n got %s\nwant %s", when, got, want)
		}
	}
	check("at first")
	n.SafePSQL("postgres", `BEGIN;
ALTER FOREIGN DATA WRAPPER w NO HANDLER OPTIONS (DROP a); ALTER FOREIGN DATA WRAPPER w RENAME TO w9;
ALTER SERVER "S" RENAME TO s9; ALTER SERVER s9 OWNER TO boss; ALTER SERVER s9 OPTIONS (DROP port);
CREATE SERVER s10 FOREIGN DATA WRAPPER w9; CREATE USER MAPPING FOR boss SERVER s9;
ALTER USER MAPPING FOR alicia SERVER s9 OPTIONS (DROP password); DROP USER MAPPING FOR PUBLIC SERVER s9;
CREATE FOREIGN TABLE ft9 (a int) SERVER s10;
ALTER FOREIGN TABLE ft ALTER a OPTIONS (DROP n), OPTIONS (DROP t), ADD COLUMN d int OPTIONS (n 'd');
ALTER FOREIGN TABLE part ALTER b OPTIONS (SET n 'r'), OPTIONS (SET t 'r');
ROLLBACK`)
	check("after ROLLBACK")
	n.Restart()
	check("after a restart")

	// USER MAPPING is not a statement on a role called mapping, even when it
	// does not parse.
	_, stderr, _ := n.PSQLCommands(n.ConnStr(), "ALTER USER MAPPING FOR alicia SERVER \"S\"")
	if !strings.Contains(stderr, "syntax error") {
		t.Errorf("incomplete ALTER USER MAPPING: %q", stderr)
	}
	tags, _, _ := n.PSQLCommands(n.ConnStr(), "ALTER SERVER \"S\" VERSION '3'", "CREATE FOREIGN TABLE ft3 (a int) SERVER \"S\"",
		"ALTER USER MAPPING FOR PUBLIC SERVER \"S\" OPTIONS (ADD x 'y')", "DROP USER MAPPING FOR PUBLIC SERVER \"S\"",
		"ALTER FOREIGN DATA WRAPPER w OPTIONS (ADD x 'y')", "ALTER FOREIGN TABLE ft3 OPTIONS (ADD x 'y')")
	if got := strings.TrimSpace(tags); got != "ALTER SERVER\nCREATE FOREIGN TABLE\nALTER USER MAPPING\nDROP USER MAPPING\nALTER FOREIGN DATA WRAPPER\nALTER FOREIGN TABLE" {
		t.Errorf("command tags:\n%s", got)
	}
}
