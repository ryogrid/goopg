package testport

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_LogicalSlotFilesOnPG: PG 18.3, started on a copy of a goopg data
// directory, sees goopg's logical slots as logical, with their plugin and
// database, and accepts them for decoding. PG tells a logical slot from a
// physical one by the database OID in the state file, which goopg used to
// write as 0. goopg itself must still return their changes after a restart.
// (M0149-0125, contract C2; recovery/t/038 is about these files.)
//
// On PG, this checks that decoding runs, not what it returns: goopg logs no
// running-xacts record when it creates a slot, so PG cannot build its
// snapshot and returns none of goopg's changes (M0149-0129, open).
func TestPort_LogicalSlotFilesOnPG(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server slot test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	node := tapnode.NewGoopg(t, repo, "pub")
	node.AppendConf("wal_level = logical")
	node.Start()
	node.SafePSQL("postgres", "CREATE TABLE t (a int); CREATE PUBLICATION pu FOR TABLE t")
	node.SafePSQL("postgres", "CREATE DATABASE app")
	node.SafePSQL("postgres", "SELECT pg_create_logical_replication_slot('sql_pg', 'pgoutput')")
	node.SafePSQL("app", "SELECT pg_create_logical_replication_slot('sql_app', 'pgoutput')")
	node.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('ph', true)")
	if _, stderr, exit := node.PSQLConnstr(node.ConnStr()+" replication=database", "CREATE_REPLICATION_SLOT wire_pg LOGICAL pgoutput", true); exit != 0 {
		t.Fatalf("CREATE_REPLICATION_SLOT: %s", stderr)
	}

	node.SafePSQL("postgres", "INSERT INTO t VALUES (1)")
	check := func(n *tapnode.Node, when, inserts string) {
		t.Helper()
		slots := n.SafePSQL("postgres", "SELECT string_agg(slot_name || ':' || slot_type || ':' || coalesce(plugin::text, '') || ':' || coalesce(database::text, ''), ' ' ORDER BY slot_name) FROM pg_replication_slots")
		if want := "ph:physical:: sql_app:logical:pgoutput:app sql_pg:logical:pgoutput:postgres wire_pg:logical:pgoutput:postgres"; slots != want {
			t.Errorf("%s: slots = %q, want %q", when, slots, want)
		}
		for _, slot := range []string{"sql_pg", "wire_pg"} {
			q := "SELECT count(*) FROM pg_logical_slot_peek_binary_changes('" + slot + "', NULL, NULL, 'proto_version', '1', 'publication_names', 'pu') WHERE get_byte(data, 0) = ascii('I')"
			// SafePSQL fails the test if the slot cannot be decoded.
			if got := n.SafePSQL("postgres", q); inserts != "" && got != inserts {
				t.Errorf("%s: %s decodes %s inserts, want %s", when, slot, got, inserts)
			}
		}
	}
	check(node, "goopg", "1")

	node.Stop(tapnode.StopFast)
	for _, slot := range []string{"ph", "sql_app", "sql_pg", "wire_pg"} {
		fi, err := os.Stat(filepath.Join(node.DataDir(), "pg_replslot", slot, "state"))
		if err != nil || fi.Size() != 200 {
			t.Errorf("%s state file: %v, err %v; want 200 bytes", slot, fi, err)
		}
	}
	pg := tapnode.ColdStartPG(t, node, "pg")
	check(pg, "PG 18.3 on a copy", "")
	pg.Stop(tapnode.StopFast)

	node.Start()
	check(node, "goopg after a restart", "1")
	node.Stop(tapnode.StopFast)
}
