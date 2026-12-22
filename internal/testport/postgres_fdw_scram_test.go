package testport

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PostgresFdwAuthScram is contrib/postgres_fdw/t/001_auth_scram.pl,
// for each combination of servers. The last one has no goopg in it: it shows
// that the checks this port adds hold for PostgreSQL. Added are the failure
// with another secret for the same password, and the option on a user mapping.
func TestPort_PostgresFdwAuthScram(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct{ node1, node2 tapnode.Flavor }{
		{tapnode.Goopg, tapnode.Goopg}, {tapnode.Goopg, tapnode.PG}, {tapnode.PG, tapnode.Goopg}, {tapnode.PG, tapnode.PG},
	} {
		// The original uses Unix-domain sockets where there are any; TCP is
		// what its line for hosts in pg_hba.conf is for.
		for _, sockets := range []bool{true, false} {
			how := "tcp"
			if sockets {
				how = "socket"
			}
			t.Run(fmt.Sprintf("%s_to_%s_%s", tc.node1, tc.node2, how), func(t *testing.T) {
				testFdwAuthScram(t, repo, tc.node1, tc.node2, sockets)
			})
		}
	}
}

func testFdwAuthScram(t *testing.T, repo string, flavor1, flavor2 tapnode.Flavor, sockets bool) {
	const user, server1, server2 = "user01", "db1_fdw", "db2_fdw"
	// The path of a socket has to be short.
	dir, err := os.MkdirTemp("", "fdwscram")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	node := func(name string, flavor tapnode.Flavor) *tapnode.Node {
		var n *tapnode.Node
		if flavor == tapnode.Goopg {
			n = tapnode.NewGoopg(t, repo, name)
		} else {
			n = tapnode.NewPGIn(t, repo, postgresFdwBin(t, repo), name)
		}
		n.AppendConf("unix_socket_directories = '" + dir + "'")
		n.Start()
		return n
	}
	node1, node2 := node("node1", flavor1), node("node2", flavor2)
	host := func(n *tapnode.Node) string {
		if sockets {
			return dir
		}
		return n.Host()
	}
	psql := func(n *tapnode.Node, db, sql string) (stdout, stderr string, exit int) {
		t.Helper()
		cmd := exec.Command(filepath.Join(tapnode.BinDir(repo), "psql"), "-X", "-A", "-t", "-q", "-v", "ON_ERROR_STOP=1",
			"-d", fmt.Sprintf("host=%s port=%s dbname=%s user=%s", host(n), n.Port(), db, user), "-f", "-")
		cmd.Env = append(os.Environ(), "PGPASSWORD=pass", "LC_ALL=C")
		cmd.Stdin = strings.NewReader(sql)
		var out, errs strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatal(err)
			}
			exit = ee.ExitCode()
		}
		return strings.TrimSpace(out.String()), errs.String(), exit
	}
	testAuth := func(n *tapnode.Node, db, table, name string) {
		t.Helper()
		if out, stderr, exit := psql(n, db, "SELECT count(1) FROM "+table); exit != 0 || out != "10" {
			t.Errorf("%s: %q, exit code %d\n%s", name, out, exit, stderr)
		}
	}
	importTable := func(server, table, schema string) string {
		t.Helper()
		_, stderr, _ := psql(node1, "db0", fmt.Sprintf("IMPORT FOREIGN SCHEMA public LIMIT TO (%s) FROM SERVER %s INTO %s;", table, server, schema))
		return stderr
	}
	testFdwAuth := func(server, table, name string) {
		t.Helper()
		if stderr := importTable(server, table, "public"); stderr != "" {
			t.Errorf("%s: %s", name, stderr)
		}
		testAuth(node1, "db0", table, name)
	}
	// The harness connects over TCP, as a user the test does not look at.
	const harness = "host all postgres 127.0.0.1/32 trust\n"
	setHBA := func(n *tapnode.Node, rules string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(n.DataDir(), "pg_hba.conf"), []byte(harness+rules), 0o600); err != nil {
			t.Fatal(err)
		}
		n.Restart()
	}

	for _, n := range []*tapnode.Node{node1, node2} {
		n.SafePSQL("postgres", "CREATE USER "+user+" WITH password 'pass'")
	}
	node1.SafePSQL("postgres", "CREATE DATABASE db0")
	node1.SafePSQL("postgres", "CREATE DATABASE db1")
	node2.SafePSQL("postgres", "CREATE DATABASE db2")
	for _, r := range []struct {
		n         *tapnode.Node
		db, table string
	}{{node1, "db1", "t"}, {node2, "db2", "t2"}} {
		r.n.SafePSQL(r.db, fmt.Sprintf(`CREATE TABLE %s AS SELECT g, g + 1 FROM generate_series(1,10) g(g);
GRANT USAGE ON SCHEMA public TO %s;
GRANT SELECT ON %[1]s TO %[2]s;`, r.table, user))
	}
	node1.SafePSQL("db0", "CREATE EXTENSION IF NOT EXISTS postgres_fdw")
	createServer := func(name string, n *tapnode.Node, db, serverOption, mappingOption string) {
		node1.SafePSQL("db0", fmt.Sprintf(`CREATE SERVER %s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (
	host '%s', port '%s', dbname '%s'%s);
CREATE USER MAPPING FOR %s SERVER %[1]s OPTIONS (user '%[6]s'%[7]s);
GRANT USAGE ON FOREIGN SERVER %[1]s TO %[6]s;`, name, host(n), n.Port(), db, serverOption, user, mappingOption))
	}
	const passthrough = ", use_scram_passthrough 'true'"
	createServer(server1, node1, "db1", passthrough, "")
	createServer(server2, node2, "db2", passthrough, "")
	createServer("mapped", node2, "db2", "", passthrough)
	createServer("off", node2, "db2", ", use_scram_passthrough 'false'", passthrough)
	node1.SafePSQL("db0", "GRANT ALL ON SCHEMA public TO "+user+"; CREATE SCHEMA other AUTHORIZATION "+user)

	const rules = "local all all scram-sha-256\nhost all all 127.0.0.1/32 scram-sha-256\n"
	setHBA(node1, rules)
	setHBA(node2, rules)

	// The secrets have the same password, but not the same salt.
	if got := importTable(server2, "t2", "other"); !strings.Contains(got, `password authentication failed for user "user01"`) {
		t.Errorf("another secret on the remote server: %q", got)
	}

	// Make the user have the same SCRAM key on both servers. Forcing to have the
	// same iteration and salt.
	secret := node1.SafePSQL("postgres", "SELECT rolpassword FROM pg_authid WHERE rolname = '"+user+"'")
	node2.SafePSQL("postgres", "ALTER ROLE "+user+" PASSWORD '"+secret+"'")

	testFdwAuth(server1, "t", "SCRAM auth on the same database cluster must succeed")
	testFdwAuth(server2, "t2", "SCRAM auth on a different database cluster must succeed")
	testAuth(node2, "db2", "t2", "SCRAM auth directly on foreign server should still succeed")
	if got := importTable("mapped", "t2", "other"); got != "" {
		t.Errorf("the option on the user mapping: %s", got)
	}
	testAuth(node1, "db0", "other.t2", "the option on the user mapping")
	if got := importTable("off", "t2", "other"); !strings.Contains(got, "ERROR:  password or GSSAPI delegated credentials required\n") {
		t.Errorf("the option of the server comes first: %q", got)
	}

	if !sockets {
		return // as in the original
	}
	// Ensure that trust connections fail without superuser opt-in.
	setHBA(node1, "local db0 all scram-sha-256\nlocal db1 all trust\n")
	setHBA(node2, "local all all password\n")
	for _, tc := range []struct{ table, name string }{
		{"t", "loopback trust on the same cluster"}, {"t2", "loopback password on a different cluster"},
	} {
		_, stderr, exit := psql(node1, "db0", "select count(1) from "+tc.table)
		if exit != 3 {
			t.Errorf("%s: exit code %d", tc.name, exit)
		}
		if !strings.Contains(stderr, `failed: authentication method requirement "scram-sha-256"`) {
			t.Errorf("%s: %s", tc.name, stderr)
		}
	}
}
