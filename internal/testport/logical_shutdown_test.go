package testport

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A fast stop waits until a logical subscriber has confirmed all WAL, and writes
// the shutdown checkpoint only then (ShutdownXLOG: WalSndInitStopping,
// WalSndWaitStopping). Only wal_sender_timeout ends the wait. The subscriber is
// kept from confirming by a lock on its table.
func TestLogicalWalsenderShutdown(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	mk := map[string]func(testing.TB, string, string, ...string) *tapnode.Node{"goopg": tapnode.NewGoopg, "pg18": tapnode.NewPG}
	for _, m := range []struct {
		pub, sub, timeout string
		confirmed         bool
	}{
		{"goopg", "goopg", "60s", true},
		{"goopg", "pg18", "60s", true},
		{"pg18", "pg18", "60s", true},
		{"goopg", "pg18", "2s", false},
		{"pg18", "pg18", "2s", false},
	} {
		t.Run(m.pub+"-"+m.sub+"-"+m.timeout, func(t *testing.T) {
			pub, sub := mk[m.pub](t, repo, "publisher"), mk[m.sub](t, repo, "subscriber")
			for _, l := range []string{"wal_level = logical", "checkpoint_timeout = 1h", "autovacuum = off", "wal_sender_timeout = " + m.timeout} {
				pub.AppendConf(l)
			}
			sub.AppendConf("autovacuum = off")
			pub.Start()
			sub.Start()
			for _, n := range []*tapnode.Node{pub, sub} {
				n.SafePSQL("postgres", "CREATE TABLE t (a int)")
			}
			pub.SafePSQL("postgres", "CREATE SEQUENCE s; SELECT nextval('s'); CREATE PUBLICATION pub FOR ALL TABLES")
			sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub WITH (copy_data = false)")
			pub.AdvanceWAL(1) // keeps the checkpoint record off a page boundary
			waitForSubCatchup(t, pub, "sub")

			holder := sub.BackgroundPSQL("postgres", true)
			holder.QuerySafe("BEGIN; LOCK TABLE t IN ACCESS EXCLUSIVE MODE")
			pub.SafePSQL("postgres", "INSERT INTO t SELECT generate_series(1, 5)")
			wantPoll(t, sub, "SELECT count(*) FROM pg_locks WHERE relation = 't'::regclass AND NOT granted", "1", "wait of the apply worker")
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				pub.Stop(tapnode.StopFast)
			}()
			if m.confirmed {
				select {
				case <-stopped:
					t.Fatal("the publisher stopped before the subscriber confirmed the WAL")
				case <-time.After(4 * time.Second):
				}
				holder.QuerySafe("COMMIT")
			}
			select {
			case <-stopped:
			case <-time.After(40 * time.Second):
				t.Error("the publisher does not stop")
			}
			if !m.confirmed {
				holder.QuerySafe("COMMIT")
				<-stopped
			}
			wantPoll(t, sub, "SELECT count(*) FROM t", "5", "rows of the subscriber")
			if !m.confirmed {
				return
			}
			out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_controldata"), pub.DataDir()).CombinedOutput()
			if err != nil {
				t.Fatalf("pg_controldata: %v\n%s", err, out)
			}
			at := regexp.MustCompile(`(?m)^Latest checkpoint location:\s*(\S+)`).FindSubmatch(out)
			if at == nil {
				t.Fatalf("no checkpoint location in\n%s", out)
			}
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub DISABLE")
			pub.Start()
			if got := pub.SafePSQL("postgres", "SELECT confirmed_flush_lsn FROM pg_replication_slots"); got != string(at[1]) {
				t.Errorf("confirmed_flush_lsn = %s, want the shutdown checkpoint %s", got, at[1])
			}
		})
	}
}
