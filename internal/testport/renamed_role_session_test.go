package testport

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_RenamedRoleOpenSessions: a session keeps the role it has, whatever
// another session does to the name: it does not become a new role that takes
// the old name.
func TestPort_RenamedRoleOpenSessions(t *testing.T) {
	c, err := cluster.New("renamed-role-sessions", cluster.Options{
		RepoRoot:     repoRoot(t),
		DataDir:      filepath.Join(t.TempDir(), "data"),
		StartupWait:  20 * time.Second,
		ShutdownWait: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	host, port, err := splitHostPort(c.ListenAddr())
	if err != nil {
		t.Fatal(err)
	}
	connect := func(user string) *sql.DB {
		t.Helper()
		db, err := sql.Open("postgres", fmt.Sprintf("host=%s port=%s user=%s dbname=postgres sslmode=disable", host, port, user))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return db
	}
	run := func(db *sql.DB, stmts ...string) {
		t.Helper()
		for _, q := range stmts {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	scalar := func(db *sql.DB, q, want string) {
		t.Helper()
		var got string
		if err := db.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %q err=%v, want %q", q, got, err, want)
		}
	}
	denied := func(db *sql.DB, q string) {
		t.Helper()
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: %v, want permission denied", q, err)
		}
	}

	su := connect("postgres")
	run(su, "CREATE ROLE a LOGIN", "CREATE ROLE m", "GRANT m TO a",
		"CREATE TABLE of_a (x text)", "INSERT INTO of_a VALUES ('a')", "ALTER TABLE of_a OWNER TO a",
		"CREATE TABLE of_m (x text)", "INSERT INTO of_m VALUES ('m')", "ALTER TABLE of_m OWNER TO m")
	login, member := connect("a"), connect("a")
	scalar(login, "SELECT x FROM of_a", "a")
	prepared, err := login.Prepare("SELECT x FROM of_a")
	if err != nil {
		t.Fatal(err)
	}
	run(member, "SET ROLE m")
	scalar(member, "SELECT x FROM of_m", "m")

	run(su, "ALTER ROLE a RENAME TO b", "CREATE ROLE a LOGIN SUPERUSER",
		"ALTER ROLE m RENAME TO n", "CREATE ROLE m",
		"CREATE TABLE secret (x text)", "INSERT INTO secret VALUES ('s')")
	scalar(login, "SELECT session_user || current_user", "bb")
	scalar(login, "SELECT x FROM of_a", "a")
	denied(login, "SELECT x FROM secret")
	var got string
	if err := prepared.QueryRow().Scan(&got); err != nil || got != "a" {
		t.Errorf("prepared: %q, %v", got, err)
	}
	scalar(member, "SELECT session_user || current_user", "bn")
	scalar(member, "SELECT x FROM of_m", "m")
	denied(member, "SELECT x FROM secret")
	run(member, "RESET ROLE")
	scalar(member, "SELECT current_user", "b")
	scalar(member, "SELECT x FROM of_a", "a")

	// A role dropped under its session, and a new superuser of that name.
	run(su, "ALTER TABLE of_a OWNER TO postgres", "DROP ROLE b", "CREATE ROLE b SUPERUSER")
	denied(login, "SELECT x FROM secret")
	denied(login, "SELECT x FROM of_a")
	denied(member, "SELECT x FROM secret")
}
