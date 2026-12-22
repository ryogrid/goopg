package testport

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// fdwCancelRemote and fdwCancelLocal make what is left of the objects of
// postgres_fdw.sql when query_cancel.sql runs after it in the same database.
const fdwCancelRemote = `
CREATE TYPE user_enum AS ENUM ('foo', 'bar', 'buz');
CREATE SCHEMA "S 1";
CREATE TABLE "S 1"."T 1" (
	"C 1" int NOT NULL, c2 int NOT NULL, c3 text, c4 timestamptz, c5 timestamp,
	c6 varchar(10), c7 char(10), c8 user_enum,
	CONSTRAINT t1_pkey PRIMARY KEY ("C 1"));
INSERT INTO "S 1"."T 1"
	SELECT id, id % 10, to_char(id, 'FM00000'), '1970-01-01'::timestamptz + ((id % 100) || ' days')::interval,
	       '1970-01-01'::timestamp + ((id % 100) || ' days')::interval, id % 10, id % 10, 'foo'::user_enum
	FROM generate_series(1, 822) id;
ANALYZE "S 1"."T 1";
`

const fdwCancelLocal = `
CREATE EXTENSION postgres_fdw;
CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '%s', dbname 'postgres');
CREATE USER MAPPING FOR CURRENT_USER SERVER loopback OPTIONS (user 'postgres');
%sCREATE FOREIGN TABLE ft1 (
	c0 int, c1 int NOT NULL, c2 int NOT NULL, c3 text, c4 timestamptz, c5 timestamp,
	c6 varchar(10), c7 char(10) default 'ft1', c8 user_enum
) SERVER loopback OPTIONS (schema_name 'S 1', table_name 'T 1');
ALTER FOREIGN TABLE ft1 DROP COLUMN c0;
ALTER FOREIGN TABLE ft1 ALTER COLUMN c1 OPTIONS (column_name 'C 1');
`

// TestPort_PostgresFdwQueryCancel runs contrib/postgres_fdw/sql/query_cancel.sql
// as pg_regress does and compares with the expected output, with goopg and with
// PostgreSQL as the remote server. What the script cannot see is checked after
// it: that the remote query has ended, and that the connection is still good.
func TestPort_PostgresFdwQueryCancel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	dir := filepath.Join(repo, "postgres/contrib/postgres_fdw")
	script, err := os.ReadFile(filepath.Join(dir, "sql/query_cancel.sql"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(dir, "expected/query_cancel.out"))
	if err != nil {
		t.Fatal(err)
	}
	for _, remoteIs := range []tapnode.Flavor{tapnode.Goopg, tapnode.PG} {
		t.Run("remote_"+string(remoteIs), func(t *testing.T) {
			local := tapnode.NewGoopg(t, repo, "local")
			local.Start()
			remote, enum := local, ""
			if remoteIs == tapnode.PG {
				remote = tapnode.NewPG(t, repo, "remote")
				remote.Start()
				enum = "CREATE TYPE user_enum AS ENUM ('foo', 'bar', 'buz');\n"
			}
			remote.SafePSQL("postgres", fdwCancelRemote)
			local.SafePSQL("postgres", fmt.Sprintf(fdwCancelLocal, remote.Port(), enum))

			start := time.Now()
			cmd := exec.Command(filepath.Join(tapnode.BinDir(repo), "psql"), "-X", "-a", "-q", "-h", "127.0.0.1",
				"-p", local.Port(), "-U", local.User(), "-d", "postgres", "-v", "HIDE_TABLEAM=on", "-v", "HIDE_TOAST_COMPRESSION=on")
			cmd.Stdin = bytes.NewReader(script)
			cmd.Env = append(os.Environ(), "PGTZ=America/Los_Angeles", "PGDATESTYLE=Postgres, MDY", "LC_MESSAGES=C")
			got, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("psql: %v\n%s", err, got)
			}
			if out := string(got); out != string(want) {
				t.Errorf("unexpected output (- want, + got):\n%s", fdwTextDiff(t, string(want), out))
			}
			if took := time.Since(start); took > 25*time.Second {
				t.Errorf("the script took %v; pgfdw_cancel_query gives up after 30 s", took)
			}
			const running = "SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%\"T 1\" r6%' AND pid <> pg_backend_pid()"
			if !remote.PollQueryUntil("postgres", running, "0") {
				t.Error("the remote query is still running")
			}

			// Outside a transaction block the connection is idle again, and the
			// next statement uses the same one.
			out, stderr, _ := local.PSQLConnstr("host=127.0.0.1 port="+local.Port()+" user=postgres dbname=postgres", `
ALTER SERVER loopback OPTIONS (ADD keep_connections 'on');
SELECT count(*) FROM ft1;
SELECT remote_backend_pid AS pid FROM postgres_fdw_get_connections(true) \gset
SET statement_timeout = '100ms';
SELECT count(*) FROM ft1 a CROSS JOIN ft1 b CROSS JOIN ft1 c CROSS JOIN ft1 d;
RESET statement_timeout;
SELECT count(*) FROM ft1;
SELECT remote_backend_pid = :pid, valid, used_in_xact, closed FROM postgres_fdw_get_connections(true);
BEGIN;
SAVEPOINT s;
SET LOCAL statement_timeout = '100ms';
SELECT count(*) FROM ft1 a CROSS JOIN ft1 b CROSS JOIN ft1 c CROSS JOIN ft1 d;
ROLLBACK TO s;
SELECT count(*) FROM ft1;
SELECT remote_backend_pid = :pid, valid, used_in_xact, closed FROM postgres_fdw_get_connections(true);
COMMIT;
`, false)
			if want := "822\n822\nt|t|f|f\n822\nt|t|t|f"; out != want {
				t.Errorf("after a cancel:\n%s\nwant\n%s\n%s", out, want, stderr)
			}
			if n := strings.Count(stderr, "ERROR:  canceling statement due to statement timeout"); n != 2 || strings.Count(stderr, "\n") != 2 {
				t.Errorf("errors: %s", stderr)
			}
			if !remote.PollQueryUntil("postgres", running, "0") {
				t.Error("a remote query is still running")
			}
		})
	}
}

// fdwTextDiff is diff -u.
func fdwTextDiff(t *testing.T, want, got string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"want": want, "got": got} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := exec.Command("diff", "-u", filepath.Join(dir, "want"), filepath.Join(dir, "got")).CombinedOutput()
	return string(out)
}

// TestPort_DeclareCursorTimeout: the plan of a cursor reads its input while it
// is opened if it starts with an aggregate, and a timeout has to end that. This
// is what a remote query of postgres_fdw is when the remote server is goopg.
func TestPort_DeclareCursorTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "cursor")
	n.Start()
	start := time.Now()
	out, stderr, _ := n.PSQLConnstr("host=127.0.0.1 port="+n.Port()+" user=postgres dbname=postgres", `
CREATE TABLE x AS SELECT g FROM generate_series(1, 1000) g;
BEGIN;
SET LOCAL statement_timeout = '100ms';
DECLARE c CURSOR FOR SELECT count(*) FROM x a, x b, x c, x d;
FETCH c;
ROLLBACK;
BEGIN;
DECLARE c CURSOR FOR SELECT count(*) FROM x a;
SET LOCAL statement_timeout = '100ms';
FETCH c;
COMMIT;
`, false)
	if out != "1000" || !strings.Contains(stderr, "ERROR:  canceling statement due to statement timeout\n") {
		t.Errorf("got %q, %s", out, stderr)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %v", took)
	}
}
