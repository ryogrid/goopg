package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_LogicalSlotRecordsItsDatabase pins pg_replication_slots.database
// for a slot made by pg_create_logical_replication_slot: PG records
// MyDatabaseId (ReplicationSlotCreate, slot.data.database) and the view shows
// that database's name, also after a restart (the state file keeps the oid).
// M0149-0109 found the column empty; owner work fixed it.
func TestPort_LogicalSlotRecordsItsDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.AppendConf("wal_level = logical")
	p.Start()
	p.SafePSQL("postgres", "CREATE DATABASE d1")
	p.SafePSQL("d1", "SELECT pg_create_logical_replication_slot('testslot', 'pgoutput')")
	const q = "SELECT database FROM pg_replication_slots WHERE slot_name = 'testslot'"
	if got := p.SafePSQL("postgres", q); got != "d1" {
		t.Fatalf("database = %q, want d1", got)
	}
	p.Restart()
	if got := p.SafePSQL("postgres", q); got != "d1" {
		t.Errorf("after restart database = %q, want d1", got)
	}
}
