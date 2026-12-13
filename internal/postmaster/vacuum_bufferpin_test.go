package postmaster

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// TestVacuumFreezeWaitsOnCursorPin: a cursor suspended on a heap page keeps
// it pinned (lazy portal), so VACUUM (FREEZE) cannot take the page's cleanup
// lock. Like PG's LockBufferForCleanup it waits (reporting wait_event
// BufferPin) and finishes once the cursor's transaction ends
// (recovery/t/048_vacuum_horizon_floor.pl). M0149-0033c.
func TestVacuumFreezeWaitsOnCursorPin(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	dsn := "host=" + addrHost(addr) + " port=" + addrPort(addr) + " user=postgres dbname=postgres sslmode=disable"
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE vac_pin_t(col1 int); INSERT INTO vac_pin_t VALUES (7); INSERT INTO vac_pin_t SELECT generate_series(1, 30) % 3; DELETE FROM vac_pin_t WHERE col1 = 0`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	cur, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Close()
	if _, err := cur.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := cur.ExecContext(ctx, "DECLARE c CURSOR FOR SELECT col1 FROM vac_pin_t WHERE col1 = 7"); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := cur.QueryRowContext(ctx, "FETCH c").Scan(&v); err != nil || v != 7 {
		t.Fatalf("FETCH c = %d, %v", v, err)
	}
	vac, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer vac.Close()
	done := make(chan error, 1)
	go func() {
		_, err := vac.ExecContext(ctx, "VACUUM (FREEZE) vac_pin_t")
		done <- err
	}()
	// The cleanup lock cannot be had while the cursor pins the page. (The
	// wait_event BufferPin report needs a server with pg_stat_activity; the
	// recovery/t/048 port polls it.)
	select {
	case err := <-done:
		t.Fatalf("VACUUM (FREEZE) finished (%v) while the cursor still pinned its page", err)
	case <-time.After(1500 * time.Millisecond):
	}
	if _, err := cur.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("VACUUM: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("VACUUM (FREEZE) still waiting after the cursor's transaction ended")
	}
}
