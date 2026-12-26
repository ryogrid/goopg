package testport

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestSequenceExactAfterCleanStop: a page logs 32 values ahead for a crash
// only. After a clean stop PostgreSQL's sequences go on without a gap; after
// a crash no value comes twice. P14-52.
func TestSequenceExactAfterCleanStop(t *testing.T) {
	c, err := cluster.New("seq-clean-stop", cluster.Options{
		RepoRoot:     repoRoot(t),
		DataDir:      filepath.Join(t.TempDir(), "data"),
		StartupWait:  30 * time.Second,
		ShutdownWait: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx := context.Background()
	query := func(sql string) [][]string {
		t.Helper()
		rows, err := c.Query(ctx, sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return rows
	}
	expect := func(when, sql, want string) {
		t.Helper()
		if got := query(sql); len(got) != 1 || got[0][0] != want {
			t.Errorf("%s: %s = %v, want %s", when, sql, got, want)
		}
	}
	for _, sql := range []string{
		"CREATE SEQUENCE up",
		"CREATE SEQUENCE untouched",
		`CREATE SCHEMA "S x"`,
		`CREATE SEQUENCE "S x".down INCREMENT -5 START 1000 MAXVALUE 1000 MINVALUE -1000`,
		"CREATE SEQUENCE round MAXVALUE 3 CYCLE",
		"CREATE UNLOGGED SEQUENCE unl",
		"CREATE TABLE t (id serial, i int GENERATED ALWAYS AS IDENTITY, v text)",
		"INSERT INTO t (v) SELECT 'x' FROM generate_series(1, 40)",
	} {
		query(sql)
	}
	for _, n := range []string{"1", "2", "3"} {
		expect("before", "SELECT nextval('up')", n)
		expect("before", "SELECT nextval('unl')", n)
		expect("before", "SELECT nextval('round')", n)
	}
	expect("before", "SELECT nextval('round')", "1")
	expect("before", `SELECT nextval('"S x".down')`, "1000")
	expect("before", `SELECT nextval('"S x".down')`, "995")
	const page = "SELECT last_value || ' ' || log_cnt || ' ' || is_called FROM "
	expect("before", page+"up", "3 30 true")

	if err := c.Restart(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	expect("clean stop", page+"up", "3 30 true")
	expect("clean stop", page+"untouched", "1 0 false")
	expect("clean stop", "SELECT nextval('up')", "4")
	expect("clean stop", page+"up", "4 32 true")
	expect("clean stop", "SELECT nextval('untouched')", "1")
	expect("clean stop", "SELECT nextval('unl')", "4")
	expect("clean stop", "SELECT nextval('round')", "2")
	expect("clean stop", `SELECT nextval('"S x".down')`, "990")
	expect("clean stop", "INSERT INTO t (v) VALUES ('y') RETURNING id || ' ' || i", "41 41")

	// The first value after the start was logged ahead again.
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	expect("crash", "SELECT nextval('up')", "37")
	expect("crash", "SELECT nextval('untouched')", "34")
	expect("crash", `SELECT nextval('"S x".down')`, "825")
	expect("crash", "SELECT nextval('unl')", "1")
	expect("crash", "INSERT INTO t (v) VALUES ('y') RETURNING id || ' ' || i", "74 74")

	if err := c.Restart(cluster.ShutdownSmart); err != nil {
		t.Fatal(err)
	}
	expect("second clean stop", "SELECT nextval('up')", "38")
}
