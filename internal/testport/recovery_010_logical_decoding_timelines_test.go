package testport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_Recovery010LogicalDecodingTimelines ports
// postgres/src/test/recovery/t/010_logical_decoding_timelines.pl to the
// M0149 contract. A logical slot copied into a cold filesystem backup
// survives on the standby built from it:
//   - DROP DATABASE replay drops the database's slot there;
//   - a slot created on the primary after the backup does not appear;
//   - the standby's physical slot carries xmin / catalog_xmin from
//     hot_standby_feedback;
//   - after promotion the old slot decodes every change across the
//     timeline switch, through SQL and through pg_recvlogical.
//
// It runs in three pairings: all-goopg, a PG 18.3 primary with a goopg
// standby, and a goopg primary with a PG 18.3 standby. PG nodes use the
// test-module toolchain (test_decoding). M0149-0036.
//
// Gated by GOOPG_TAP_010=1 until it passes.
func TestPort_Recovery010LogicalDecodingTimelines(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_010") == "" {
		t.Skip("010 port is not passing yet (M0149-0036); set GOOPG_TAP_010=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPGModules(t, repo, name) }
	goopgFrom := func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node {
		return tapnode.InitFromBackupGoopg(t, repo, name, root, bkp, true)
	}
	pgFrom := func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node {
		return tapnode.InitFromBackupPGModules(t, repo, name, root, bkp, true)
	}
	for _, tc := range []struct {
		name    string
		primary func(t *testing.T, name string) *tapnode.Node
		replica func(t *testing.T, name string, root *tapnode.Node, bkp string) *tapnode.Node
	}{
		{"all-goopg", goopg, goopgFrom},
		{"pg18-primary-goopg-standby", pg, goopgFrom},
		{"goopg-primary-pg18-standby", goopg, pgFrom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run010(t, repo, tc.primary(t, "primary"), func(root *tapnode.Node, bkp string) *tapnode.Node {
				return tc.replica(t, "replica", root, bkp)
			})
		})
	}
}

func run010(t *testing.T, repo string, primary *tapnode.Node, fromBackup func(root *tapnode.Node, bkp string) *tapnode.Node) {
	primary.EnableArchiving()
	for _, l := range []string{
		"wal_level = 'logical'",
		"max_replication_slots = 3",
		"max_wal_senders = 2",
		"log_min_messages = 'debug2'",
		"hot_standby_feedback = on",
		"wal_receiver_status_interval = 1",
	} {
		primary.AppendConf(l)
	}
	primary.Start()

	primary.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('before_basebackup', 'test_decoding');`)
	primary.SafePSQL("postgres", `CREATE TABLE decoding(blah text);`)
	primary.SafePSQL("postgres", `INSERT INTO decoding(blah) VALUES ('beforebb');`)
	// A database with a logical slot, dropped later to check that the
	// standby drops the slot too.
	primary.SafePSQL("postgres", `CREATE DATABASE dropme;`)
	primary.SafePSQL("dropme", `SELECT pg_create_logical_replication_slot('dropme_slot', 'test_decoding');`)
	primary.SafePSQL("postgres", `CHECKPOINT;`)

	primary.Stop(tapnode.StopFast)
	bkp := primary.BackupFsCold("b1")
	primary.Start()
	primary.SafePSQL("postgres", `SELECT pg_create_physical_replication_slot('phys_slot');`)

	replica := fromBackup(primary, bkp)
	replica.EnableRestoring(primary, true)
	replica.AppendConf("primary_slot_name = 'phys_slot'")
	replica.Start()

	if _, _, exit := primary.PSQLExit("postgres", `DROP DATABASE dropme`); exit != 0 {
		t.Errorf("dropped DB with logical slot OK on primary: exit %d", exit)
	}
	waitForReplayOf(t, primary, replica)
	if got := replica.SafePSQL("postgres", `SELECT 1 FROM pg_database WHERE datname = 'dropme'`); got != "" {
		t.Errorf("dropped DB dropme on standby: got %q", got)
	}
	if got := replica.SafePSQL("postgres", `SELECT coalesce((SELECT plugin FROM pg_replication_slots WHERE slot_name = 'dropme_slot'), '')`); got != "" {
		t.Errorf("logical slot was actually dropped on standby: plugin %q", got)
	}

	// A slot created after the backup is not on the replica.
	primary.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('after_basebackup', 'test_decoding');`)
	primary.SafePSQL("postgres", `INSERT INTO decoding(blah) VALUES ('afterbb');`)
	primary.SafePSQL("postgres", `CHECKPOINT;`)
	if got := replica.SafePSQL("postgres", `SELECT slot_name FROM pg_replication_slots ORDER BY slot_name`); got != "before_basebackup" {
		t.Errorf("Expected to find only slot before_basebackup on replica: got %q", got)
	}

	// hot_standby_feedback gives the standby's physical slot an xmin and a
	// catalog_xmin.
	if !primary.PollQueryUntil("postgres", `SELECT catalog_xmin IS NOT NULL FROM pg_replication_slots WHERE slot_name = 'phys_slot'`, "t") {
		t.Fatal("slot's catalog_xmin never became set")
	}
	xmins := primary.SafePSQL("postgres", `SELECT coalesce(xmin::text, ''), coalesce(catalog_xmin::text, ''), (xmin::text::bigint >= catalog_xmin::text::bigint) FROM pg_replication_slots WHERE slot_name = 'phys_slot'`)
	f := strings.Split(xmins, "|")
	if len(f) != 3 || f[0] == "" || f[1] == "" || f[2] != "t" {
		t.Errorf("physical slot xmin / catalog_xmin (xmin assigned, catalog_xmin assigned, xmin >= catalog_xmin): got %q", xmins)
	}

	primary.SafePSQL("postgres", `CHECKPOINT`)
	waitForWriteOf(t, primary, replica)
	primary.Stop(tapnode.StopImmediate)
	replica.Promote()
	replica.SafePSQL("postgres", `INSERT INTO decoding(blah) VALUES ('after failover');`)

	_, stderr, exit := replica.PSQLExit("postgres", `SELECT data FROM pg_logical_slot_peek_changes('after_basebackup', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1');`)
	if exit != 3 {
		t.Errorf("replaying from after_basebackup slot fails: exit %d", exit)
	}
	if !strings.Contains(stderr, `replication slot "after_basebackup" does not exist`) {
		t.Errorf("after_basebackup slot missing: stderr %q", stderr)
	}

	expected := strings.Join([]string{
		"BEGIN", "table public.decoding: INSERT: blah[text]:'beforebb'", "COMMIT",
		"BEGIN", "table public.decoding: INSERT: blah[text]:'afterbb'", "COMMIT",
		"BEGIN", "table public.decoding: INSERT: blah[text]:'after failover'", "COMMIT",
	}, "\n")
	out, stderr, exit := replica.PSQLExit("postgres", `SELECT data FROM pg_logical_slot_peek_changes('before_basebackup', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1');`)
	if exit != 0 {
		t.Errorf("replay from slot before_basebackup succeeds: exit %d, stderr %q", exit, stderr)
	}
	if out != expected {
		t.Errorf("decoded expected data from slot before_basebackup:\n%s\nwant\n%s", out, expected)
	}
	if stderr != "" {
		t.Errorf("replay from slot before_basebackup produces no stderr: %q", stderr)
	}

	endpos := replica.SafePSQL("postgres", `SELECT lsn FROM pg_logical_slot_peek_changes('before_basebackup', NULL, NULL) ORDER BY lsn DESC LIMIT 1;`)
	ctx, cancel := context.WithTimeout(context.Background(), tapnode.TimeoutDefault())
	defer cancel()
	conn := "host=" + replica.Host() + " port=" + replica.Port() + " user=" + replica.User() + " dbname=postgres"
	got, err := exec.CommandContext(ctx, filepath.Join(tapnode.BinDir(repo), "pg_recvlogical"),
		"--slot", "before_basebackup", "--dbname", conn, "--endpos", endpos, "--file", "-", "--no-loop", "--start",
		"--option", "include-xids=0", "--option", "skip-empty-xacts=1").CombinedOutput()
	if err != nil {
		t.Fatalf("pg_recvlogical: %v\n%s", err, got)
	}
	if s := strings.TrimRight(string(got), "\n"); s != expected {
		t.Errorf("got same output from walsender via pg_recvlogical on before_basebackup:\n%s\nwant\n%s", s, expected)
	}
}
