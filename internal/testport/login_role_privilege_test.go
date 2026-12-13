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

// TestPort_LoginRolePrivileges: a role that connects directly has its own
// privileges, not a superuser's, and keeps the relations it owns across a
// restart — also in a database made by CREATE DATABASE. M0146-0162.
func TestPort_LoginRolePrivileges(t *testing.T) {
	c, err := cluster.New("login-role-privileges", cluster.Options{
		RepoRoot:     repoRoot(t),
		DataDir:      filepath.Join(t.TempDir(), "data"),
		StartupWait:  20 * time.Second,
		ShutdownWait: 20 * time.Second,
		SyncInit:     true,
		SyncRuntime:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()

	connect := func(user, dbname string) *sql.DB {
		t.Helper()
		host, port, err := splitHostPort(c.ListenAddr())
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("postgres", fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=disable", host, port, user, dbname))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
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
	refused := func(db *sql.DB, q, want string) {
		t.Helper()
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", q, err, want)
		}
	}
	scalar := func(db *sql.DB, q, want string) {
		t.Helper()
		var got string
		if err := db.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %q err=%v, want %q", q, got, err, want)
		}
	}

	su := connect("postgres", "postgres")
	run(su, "CREATE ROLE lu LOGIN", "CREATE ROLE boss LOGIN SUPERUSER", "CREATE DATABASE other")
	su.Close()
	for _, dbname := range []string{"postgres", "other"} {
		su := connect("postgres", dbname)
		run(su, "GRANT ALL ON SCHEMA public TO lu",
			"CREATE TABLE secret (a int)", "INSERT INTO secret VALUES (42)",
			"CREATE TABLE given (id serial, v int)", "ALTER TABLE given OWNER TO lu",
			"CREATE TABLE kept (a int)",
			"BEGIN", "ALTER TABLE kept OWNER TO lu", "ROLLBACK")
		su.Close()

		lu := connect("lu", dbname)
		scalar(lu, "SELECT current_setting('is_superuser')", "off")
		refused(lu, "SELECT * FROM secret", "permission denied for table secret")
		refused(lu, "SELECT * FROM kept", "permission denied for table kept")
		refused(lu, "SET ROLE postgres", `permission denied to set role "postgres"`)
		refused(lu, "SET SESSION AUTHORIZATION postgres", `permission denied to set session authorization "postgres"`)
		run(lu, "RESET ROLE", "RESET SESSION AUTHORIZATION")
		refused(lu, "SELECT * FROM secret", "permission denied for table secret")
		// Its own relations, and one it was given: the serial column's
		// sequence follows the table.
		run(lu, "CREATE TABLE mine (a int)", "INSERT INTO mine VALUES (1)", "TRUNCATE mine",
			"INSERT INTO mine VALUES (2)", "INSERT INTO given (v) VALUES (1)")
		lu.Close()

		boss := connect("boss", dbname)
		scalar(boss, "SELECT current_setting('is_superuser')", "on")
		scalar(boss, "SELECT a FROM secret", "42")
		run(boss, "CREATE TABLE bosst (a int)")
		boss.Close()
	}

	if err := c.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	for _, dbname := range []string{"postgres", "other"} {
		lu := connect("lu", dbname)
		refused(lu, "SELECT * FROM secret", "permission denied for table secret")
		refused(lu, "SELECT * FROM kept", "permission denied for table kept")
		scalar(lu, "SELECT a FROM mine", "2")
		if dbname == "postgres" {
			// Elsewhere the serial default is lost at a restart (M0146-0160).
			run(lu, "INSERT INTO given (v) VALUES (2)")
		}
		for rel, owner := range map[string]string{"mine": "lu", "given": "lu", "given_id_seq": "lu", "secret": "postgres", "bosst": "boss"} {
			scalar(lu, "SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = '"+rel+"'", owner)
		}
		lu.Close()
	}
}

// TestPort_ManyRoles: role names that overflow the first page of
// pg_authid_rolname_index split it. CREATE ROLE used to fail from there on,
// for the life of the cluster. M0146-0162.
func TestPort_ManyRoles(t *testing.T) {
	c, err := cluster.New("many-roles", cluster.Options{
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
	for i := 0; i < 250; i++ {
		if err := runSQLSimple(t, c, fmt.Sprintf("CREATE ROLE many_%03d", i)); err != nil {
			t.Fatalf("CREATE ROLE many_%03d: %v", i, err)
		}
	}
	const q = "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'many%'"
	if got := queryScalar(t, c, q); got != "250" {
		t.Errorf("%s = %s, want 250", q, got)
	}
	if err := c.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if got := queryScalar(t, c, q); got != "250" {
		t.Errorf("after a restart: %s = %s, want 250", q, got)
	}
}
