package testport

import (
	"fmt"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_StandbyNeverAheadOfPrimaryCrash: a standby holds nothing the
// primary can lose. Asynchronous commits are streamed only once they are
// flushed (XLogSendPhysical stops at GetFlushRecPtr), so after a crash of the
// primary the standby has no row the primary lacks, and it goes on streaming.
// M0149-0111.
func TestPort_StandbyNeverAheadOfPrimaryCrash(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	for _, tc := range []struct {
		name    string
		primary func(string) *tapnode.Node
		standby func(t testing.TB, repo, name string, root *tapnode.Node, backupPath string, hasStreaming bool) *tapnode.Node
	}{
		{"all-goopg", goopg, tapnode.InitFromBackupGoopg},
		{"goopg-primary-pg18-standby", goopg, tapnode.InitFromBackupPG},
		{"all-pg18-reference", pg, tapnode.InitFromBackupPG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := tc.primary("primary")
			primary.AppendConf("wal_writer_delay = 10000ms")
			primary.AppendConf("synchronous_commit = off")
			// A dirty page the bgwriter writes out would flush the WAL up to it.
			primary.AppendConf("bgwriter_lru_maxpages = 0")
			primary.Start()
			primary.SafePSQL("postgres", "CREATE TABLE t (a int)")
			standby := tc.standby(t, repo, "standby", primary, primary.Backup("b"), true)
			standby.Start()
			if !standby.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_wal_receiver WHERE status = 'streaming'", "1") {
				t.Fatal("the standby does not stream")
			}
			for i := range 3 {
				for j := range 20 {
					primary.SafePSQL("postgres", fmt.Sprintf("INSERT INTO t VALUES (%d)", 100*i+j))
				}
				time.Sleep(300 * time.Millisecond) // time enough to send what may be sent
				primary.Crash()
				ahead := standby.SafePSQL("postgres", "SELECT coalesce(string_agg(a::text, ',' ORDER BY a), '-') FROM t")
				primary.Start()
				kept := primary.SafePSQL("postgres", "SELECT coalesce(string_agg(a::text, ',' ORDER BY a), '-') FROM t")
				if len(ahead) > len(kept) || len(ahead) == len(kept) && ahead != kept {
					t.Errorf("crash %d: the primary lost rows the standby has:\nprimary %s\nstandby %s", i+1, kept, ahead)
				}
				primary.SafePSQL("postgres", fmt.Sprintf("SET synchronous_commit = on; INSERT INTO t VALUES (%d)", 100*i+99))
				want := primary.SafePSQL("postgres", "SELECT count(*), sum(a) FROM t")
				if !standby.PollQueryUntil("postgres", "SELECT count(*) || '|' || sum(a) FROM t", want) {
					t.Fatalf("crash %d: the standby has %s, the primary %s", i+1, standby.SafePSQL("postgres", "SELECT count(*), sum(a) FROM t"), want)
				}
			}
		})
	}
}

// TestPort_NextvalSurvivesCrash: a sequence never hands out a value twice, also
// when nothing but nextval ran before a crash. M0149-0111.
func TestPort_NextvalSurvivesCrash(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.AppendConf("wal_writer_delay = 10000ms")
		n.AppendConf("bgwriter_lru_maxpages = 0")
		n.Start()
		n.SafePSQL("postgres", "CREATE SEQUENCE s; CREATE SEQUENCE v")
		n.SafePSQL("postgres", "SELECT nextval('s') FROM generate_series(1, 5)")
		n.SafePSQL("postgres", "SELECT setval('v', 100)")
		n.Crash()
		n.Start()
		if got := n.SafePSQL("postgres", "SELECT nextval('s') > 5, nextval('v')"); got != "t|101" {
			t.Errorf("%s: after a crash nextval gives %s, want t|101", n.Name(), got)
		}
		n.Stop(tapnode.StopFast)
	}
}
