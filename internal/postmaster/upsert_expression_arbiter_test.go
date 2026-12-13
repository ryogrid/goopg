package postmaster

import (
	"context"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
)

// TestUpsertExpressionArbiterUpdatesOwnRow pins AI-20261210-000429-001
// (insert-conflict-do-update-2). ON CONFLICT (lower(key)) DO UPDATE SET
// key = EXCLUDED.key changes the column but not the arbiter's key value.
// The new version must not be reported as a duplicate of the version it
// replaces: as in ExecUpdate, the unique check runs after the old version
// is stamped deleted. A real collision with another row still raises
// 23505, on the arbiter and on a secondary unique index.
func TestUpsertExpressionArbiterUpdatesOwnRow(t *testing.T) {
	// An initdb-built cluster, like a real one: expression index keys are
	// in the tuple key format there and are probed.
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	srv := startDBIDRestartServer(t, dir)
	defer srv.close(t)
	db := srv.open(t, "postgres")
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(q string) error {
		_, err := conn.ExecContext(ctx, q)
		return err
	}
	for _, q := range []string{
		`CREATE TABLE upx (key text NOT NULL, payload text)`,
		`CREATE UNIQUE INDEX ON upx (lower(key)) INCLUDE (payload)`,
		`INSERT INTO upx VALUES ('FooFoo', 'insert1'), ('bar', 'b')`,
		`INSERT INTO upx VALUES ('FOOFOO', 'insert2') ON CONFLICT (lower(key)) DO UPDATE SET key = EXCLUDED.key, payload = upx.payload || ' updated by insert2'`,
		`CREATE TABLE upy (a int PRIMARY KEY, b int UNIQUE)`,
		`INSERT INTO upy VALUES (1, 1), (2, 2)`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var key, payload string
	if err := conn.QueryRowContext(ctx, `SELECT key, payload FROM upx WHERE lower(key) = 'foofoo'`).Scan(&key, &payload); err != nil {
		t.Fatal(err)
	}
	if key != "FOOFOO" || payload != "insert1 updated by insert2" {
		t.Fatalf("row = (%q, %q), want (FOOFOO, insert1 updated by insert2)", key, payload)
	}
	for _, q := range []string{
		`INSERT INTO upx VALUES ('BAR', 'n') ON CONFLICT (lower(key)) DO UPDATE SET key = 'foofoo'`,
		`INSERT INTO upy VALUES (1, 9) ON CONFLICT (a) DO UPDATE SET b = 2`,
	} {
		if err := exec(q); err == nil || !strings.Contains(err.Error(), "duplicate key value violates unique constraint") {
			t.Fatalf("%s: err = %v, want a unique violation", q, err)
		}
	}
}
