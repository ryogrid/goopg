package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CommitWaitsForSyncStandby: with a synchronous standby that is not
// there, every form of commit waits, the transaction stays invisible to others
// meanwhile, and a cancel or the end of the session ends the wait with PG's
// WARNING, the row being committed. PG 18.3 runs the same. P17-150.
func TestPort_CommitWaitsForSyncStandby(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for commits")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const waiter = "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'IPC' AND wait_event = 'SyncRep'"
	const canceled = "WARNING:  canceling wait for synchronous replication due to user request\n" +
		"DETAIL:  The transaction has already committed locally, but might not have been replicated to the standby."
	const terminated = "WARNING:  canceling the wait for synchronous replication and terminating connection due to administrator command\n" +
		"DETAIL:  The transaction has already committed locally, but might not have been replicated to the standby."
	for _, tc := range []struct {
		name string
		mk   func(t *testing.T) *tapnode.Node
	}{
		{"pg", func(t *testing.T) *tapnode.Node { return tapnode.NewPG(t, repo, "pg") }},
		{"goopg", func(t *testing.T) *tapnode.Node { return tapnode.NewGoopg(t, repo, "goopg") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := tc.mk(t)
			n.AppendConf("max_prepared_transactions = 5")
			n.Start()
			n.SafePSQL("postgres", "CREATE TABLE t (id int)")
			n.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (100); PREPARE TRANSACTION 'c'")
			n.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (101); PREPARE TRANSACTION 'r'")
			n.SafePSQL("postgres", "ALTER SYSTEM SET synchronous_standby_names = 'nobody'")
			n.Reload()
			if !n.PollQueryUntil("postgres", "SHOW synchronous_standby_names", "nobody") {
				t.Fatal("synchronous_standby_names not loaded")
			}

			type result struct {
				out, err string
				code     int
			}
			id := 0
			var hold time.Duration // the wait must last this long
			// run starts sql, expects it to wait, ends the wait with fn and
			// returns what the client got.
			run := func(name, sql, fn string) result {
				t.Helper()
				ch := make(chan result, 1)
				go func() {
					o, e, c := n.PSQLExit("postgres", sql)
					ch <- result{o, e, c}
				}()
				deadline := time.Now().Add(60 * time.Second)
				for {
					select {
					case r := <-ch:
						t.Fatalf("%s did not wait for the standby: %+v", name, r)
					default:
					}
					if n.SafePSQL("postgres", waiter) == "1" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: no backend waits in SyncRep", name)
					}
					time.Sleep(20 * time.Millisecond)
				}
				if hold > 0 {
					time.Sleep(hold)
					if got := n.SafePSQL("postgres", waiter); got != "1" {
						t.Errorf("%s: the wait ended by itself", name)
					}
				}
				if id > 0 {
					if got := n.SafePSQL("postgres", fmt.Sprintf("SELECT count(*) FROM t WHERE id = %d", id)); got != "0" {
						t.Errorf("%s: the row is visible before the standby has it", name)
					}
				}
				n.SafePSQL("postgres", "SELECT "+fn+"(pid) FROM pg_stat_activity WHERE wait_event = 'SyncRep'")
				select {
				case r := <-ch:
					if id > 0 {
						if got := n.SafePSQL("postgres", fmt.Sprintf("SELECT count(*) FROM t WHERE id = %d", id)); got != "1" {
							t.Errorf("%s: the row is not committed", name)
						}
					}
					return r
				case <-time.After(60 * time.Second):
					t.Fatalf("%s goes on waiting after %s", name, fn)
				}
				return result{}
			}
			cancel := func(name, sql string) {
				t.Helper()
				if r := run(name, sql, "pg_cancel_backend"); r.code != 0 || !strings.Contains(r.err, canceled) {
					t.Errorf("%s, canceled: exit %d, stderr %q", name, r.code, r.err)
				}
			}
			id = 1
			cancel("autocommit", "INSERT INTO t VALUES (1)")
			id = 2
			cancel("block", "BEGIN; INSERT INTO t VALUES (2); COMMIT;")
			id = 3
			cancel("COPY", "COPY t FROM STDIN;\n3\n\\.\n")
			id = 4
			cancel("SET LOCAL", "BEGIN; SET LOCAL synchronous_commit = remote_apply; INSERT INTO t VALUES (4); COMMIT;")
			id = 5
			cancel("COMMIT in DO", "DO $$ BEGIN INSERT INTO t VALUES (5); COMMIT; END $$;")
			id = 100
			cancel("COMMIT PREPARED", "COMMIT PREPARED 'c'")
			id = 0
			cancel("ROLLBACK PREPARED", "ROLLBACK PREPARED 'r'")
			cancel("PREPARE TRANSACTION", "BEGIN; INSERT INTO t VALUES (102); PREPARE TRANSACTION 'p'")
			cancel("CREATE TABLE", "CREATE TABLE u (id int)")
			cancel("ALTER DATABASE", "ALTER DATABASE template1 SET work_mem = '5MB'")
			cancel("CREATE ROLE", "CREATE ROLE sync_role")

			id = 6
			r := run("terminated", "INSERT INTO t VALUES (6) RETURNING 'returned'", "pg_terminate_backend")
			if r.code != 2 || !strings.Contains(r.err, terminated) || strings.Contains(r.err, "FATAL") {
				t.Errorf("terminated: exit %d, stdout %q, stderr %q", r.code, r.out, r.err)
			}

			// statement_timeout is over when the transaction ends.
			id, hold = 0, time.Second
			cancel("COMMIT, statement_timeout", "SET statement_timeout = 500;\nBEGIN;\nINSERT INTO t VALUES (104);\nCOMMIT;")
			cancel("PREPARE TRANSACTION, statement_timeout", "SET statement_timeout = 500;\nBEGIN;\nINSERT INTO t VALUES (103);\nPREPARE TRANSACTION 'q';")
			hold = 0

			// A lost client does not end the wait.
			lost := exec.Command(filepath.Join(tapnode.BinDir(repo), "psql"), "-X", "-h", n.Host(), "-p", n.Port(), "-U", n.User(), "-d", "postgres", "-c", "INSERT INTO t VALUES (11)")
			if err := lost.Start(); err != nil {
				t.Fatal(err)
			}
			if !n.PollQueryUntil("postgres", waiter, "1") {
				t.Fatal("no backend waits in SyncRep")
			}
			_ = lost.Process.Kill()
			_ = lost.Wait()
			time.Sleep(2 * time.Second)
			if got := n.SafePSQL("postgres", waiter); got != "1" {
				t.Errorf("the wait ended with the client: %q waiting", got)
			}
			if got := n.SafePSQL("postgres", "SELECT count(*) FROM t WHERE id = 11"); got != "0" {
				t.Error("the row of the lost client is visible before the standby has it")
			}
			n.SafePSQL("postgres", "SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE wait_event = 'SyncRep'")
			if !n.PollQueryUntil("postgres", "SELECT count(*) FROM t WHERE id = 11", "1") {
				t.Error("a cancel does not end the wait after the client is lost")
			}

			// None of these waits.
			for _, sql := range []string{
				"SELECT count(*) FROM t",
				"SET synchronous_commit = local; INSERT INTO t VALUES (7)",
				"SET synchronous_commit = off; INSERT INTO t VALUES (8)",
				"BEGIN; INSERT INTO t VALUES (9); ROLLBACK",
			} {
				start := time.Now()
				if _, e, c := n.PSQLExit("postgres", sql); c != 0 || strings.Contains(e, "canceling") {
					t.Errorf("%s: exit %d, %q after %v", sql, c, e, time.Since(start))
				}
			}

			// Removing the standbys from the configuration ends the waits.
			done := make(chan string, 1)
			go func() {
				_, e, _ := n.PSQLExit("postgres", "INSERT INTO t VALUES (10)")
				done <- e
			}()
			if !n.PollQueryUntil("postgres", waiter, "1") {
				t.Fatal("no backend waits in SyncRep")
			}
			n.SafePSQL("postgres", "ALTER SYSTEM RESET synchronous_standby_names")
			n.Reload()
			select {
			case e := <-done:
				if e != "" {
					t.Errorf("after the reset: %q", e)
				}
			case <-time.After(60 * time.Second):
				t.Error("the wait goes on after synchronous_standby_names was reset")
			}
		})
	}
}

// TestPort_RemoteApplyIsVisibleOnStandby: a commit with synchronous_commit =
// remote_apply returns once the standby shows the row, also when replay is
// slow, and does not have to wait for wal_receiver_status_interval. P17-150.
func TestPort_RemoteApplyIsVisibleOnStandby(t *testing.T) {
	if testing.Short() {
		t.Skip("starts standbys")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	newGoopg := func(t *testing.T) *tapnode.Node { return tapnode.NewGoopg(t, repo, "primary") }
	newPG := func(t *testing.T) *tapnode.Node { return tapnode.NewPG(t, repo, "primary") }
	for _, tc := range []struct {
		name    string
		primary func(t *testing.T) *tapnode.Node
		pg      bool // the standby
	}{
		{"goopg-goopg", newGoopg, false},
		{"goopg-pg", newGoopg, true},
		{"pg-goopg", newPG, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.primary(t)
			p.AppendConf("max_wal_senders = 5")
			p.AppendConf("wal_level = replica")
			p.Start()
			p.SafePSQL("postgres", "CREATE TABLE t (id int)")
			bkp := p.Backup("b")
			var s *tapnode.Node
			if tc.pg {
				s = tapnode.InitFromBackupPG(t, repo, "standby", p, bkp, true)
			} else {
				s = tapnode.InitFromBackupGoopg(t, repo, "standby", p, bkp, true)
			}
			// A reply only for the status interval would come too late.
			s.AppendConf("wal_receiver_status_interval = 3600s")
			s.AppendConf("recovery_min_apply_delay = 300ms")
			s.Start()
			p.SafePSQL("postgres", "ALTER SYSTEM SET synchronous_standby_names = 'standby'")
			p.Reload()
			if !p.PollQueryUntil("postgres", "SELECT sync_state FROM pg_stat_replication", "sync") {
				t.Fatal("the standby did not become synchronous")
			}
			for i := 1; i <= 8; i++ {
				start := time.Now()
				p.SafePSQL("postgres", fmt.Sprintf("SET synchronous_commit = remote_apply; INSERT INTO t VALUES (%d)", i))
				took := time.Since(start)
				if got := s.SafePSQL("postgres", fmt.Sprintf("SELECT count(*) FROM t WHERE id = %d", i)); got != "1" {
					t.Fatalf("row %d is not on the standby after its commit returned (%v)", i, took)
				}
				if took < 250*time.Millisecond {
					t.Errorf("commit %d returned after %v, before the standby's 300ms delay", i, took)
				}
			}
			// Its commits are made by the server, not by the session.
			p.SafePSQL("postgres", "SET synchronous_commit = remote_apply; CREATE DATABASE d")
			if got := s.SafePSQL("postgres", "SELECT count(*) FROM pg_database WHERE datname = 'd'"); got != "1" {
				t.Error("the new database is not on the standby after CREATE DATABASE returned")
			}
			// synchronous_commit = on does not wait for the replay, and its
			// flush reply comes at once.
			p.SafePSQL("postgres", "INSERT INTO t VALUES (9)")
			if got := p.SafePSQL("postgres", "SELECT flush_lsn >= pg_current_wal_flush_lsn() FROM pg_stat_replication"); got != "t" {
				t.Errorf("flush_lsn is behind after a synchronous commit: %q", got)
			}
		})
	}
}
