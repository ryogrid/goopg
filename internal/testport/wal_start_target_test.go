package testport

import (
	"context"
	"crypto/md5"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// targetPoints is what a recovery target can name in the WAL that
// walTargetPrimary writes. Each number is a row of table tg and a transaction.
type targetPoints struct {
	bkp                    string
	backupLSN, lsn3, time4 string
	xid2, xid6             string
	control                string // pg_control of a checkpoint between 4 and 5
	firstArchived          string // the segments from here on come from the archive if they are not all in pg_wal
}

// TestPort_WALStartTarget compares with PostgreSQL where recovery ends if the
// target is in pg_wal (docs/design/postgres-fdw/21-reading-wal.md).
func TestPort_WALStartTarget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping recovery tests in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, f := range []struct {
		name string
		new  func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
		from func(t testing.TB, repo, name string, root *tapnode.Node, bkp string, streaming bool) *tapnode.Node
	}{
		{"goopg", tapnode.NewGoopg, tapnode.InitFromBackupGoopg},
		{"pg18", tapnode.NewPG, tapnode.InitFromBackupPG},
	} {
		t.Run(f.name, func(t *testing.T) {
			primary := f.new(t, repo, "primary")
			p := walTargetPrimary(t, primary)
			segments := walSegments(t, primary.ArchiveDir())
			// node has all WAL in pg_wal or, if split is set, a part of it.
			node := func(t *testing.T, bkp string, standby, split bool, conf ...string) *tapnode.Node {
				n := f.from(t, repo, "node", primary, bkp, false)
				n.EnableRestoring(primary, standby)
				n.AppendConf("archive_mode = off")
				if !split {
					n.AppendConf("restore_command = 'false'")
				}
				for _, s := range segments {
					if !split || filepath.Base(s) < p.firstArchived {
						copyFile(t, s, filepath.Join(n.DataDir(), "pg_wal", filepath.Base(s)))
					}
				}
				for _, c := range conf {
					n.AppendConf(c)
				}
				return n
			}
			t.Run("promote", func(t *testing.T) { walTargetPromote(t, p, node) })
			t.Run("pause", func(t *testing.T) { walTargetPause(t, p, node) })
			t.Run("shutdown", func(t *testing.T) { walTargetShutdown(t, p, node) })
			t.Run("label", func(t *testing.T) { walTargetLabel(t, p, node) })
			t.Run("timeline", func(t *testing.T) { walTargetTimeline(t, p, node) })
			t.Run("running", func(t *testing.T) {
				standby := f.from(t, repo, "standby", primary, p.bkp, true)
				standby.AppendConf("archive_mode = off")
				walTargetRunning(t, primary, standby)
			})
			t.Run("fatal", func(t *testing.T) { walTargetFatal(t, primary, p, node) })
		})
	}
}

// startToExit starts a server that is expected to end by itself and returns its
// log. (StartExpectExit waits a minute for PostgreSQL.)
func startToExit(t *testing.T, n *tapnode.Node) string {
	t.Helper()
	if n.Flavor() == tapnode.Goopg {
		if !n.StartExpectExit(60 * time.Second) {
			t.Fatalf("the server runs:\n%s", n.LogFrom(0))
		}
		return n.LogFrom(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	socket, err := os.MkdirTemp("/tmp", "goopg") // its name must be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socket)
	cmd := exec.CommandContext(ctx, filepath.Join(tapnode.BinDir(repoRoot(t)), "postgres"), "-D", n.DataDir(), "-c", "listen_addresses=", "-c", "unix_socket_directories="+socket)
	out, _ := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the server runs:\n%s", out)
	}
	return string(out)
}

func walTargetPrimary(t *testing.T, primary *tapnode.Node) targetPoints {
	var p targetPoints
	primary.EnableArchiving()
	for _, c := range []string{"wal_level = replica", "wal_keep_size = 1GB", "autovacuum = off", "checkpoint_timeout = 1h", "max_prepared_transactions = 5"} {
		primary.AppendConf(c)
	}
	primary.Start()
	q := func(sql string) string { return primary.SafePSQL("postgres", sql) }
	insert := func(a int) string {
		return strings.TrimSpace(q(fmt.Sprintf("begin; insert into tg values (%d); select pg_current_xact_id(); commit", a)))
	}
	q("create table tg (a int); insert into tg values (1)")
	p.bkp = primary.Backup("target")
	label, err := os.ReadFile(filepath.Join(p.bkp, "backup_label"))
	if err != nil {
		t.Fatal(err)
	}
	p.backupLSN = regexp.MustCompile(`START WAL LOCATION: (\S+)`).FindStringSubmatch(string(label))[1]
	p.xid2 = insert(2)
	insert(3)
	p.lsn3 = q("select pg_current_wal_lsn()")
	q("select pg_create_restore_point('rp')")
	insert(4)
	p.firstArchived = q("select pg_walfile_name(pg_switch_wal())")
	q("select pg_sleep(0.1)")
	p.time4 = q("select clock_timestamp()")
	q("select pg_sleep(0.1)")
	q("checkpoint")
	p.control = filepath.Join(t.TempDir(), "pg_control")
	copyFile(t, filepath.Join(primary.DataDir(), "global", "pg_control"), p.control)
	insert(5)
	p.xid6 = strings.TrimSpace(q("begin; insert into tg values (6); select pg_current_xact_id(); prepare transaction 'p6'"))
	insert(7)
	q("commit prepared 'p6'")
	insert(8)
	last := q("select pg_walfile_name(pg_switch_wal())")
	if !primary.PollQueryUntil("postgres", "select last_archived_wal >= '"+last+"' from pg_stat_archiver", "t") {
		t.Fatal("the segments are not archived")
	}
	return p
}

const targetEarly = "requested recovery stop point is before consistent recovery point"

type targetNode func(t *testing.T, bkp string, standby, split bool, conf ...string) *tapnode.Node

const targetRows = "select string_agg(a::text, ' ' order by a) from tg"

// historyReason is the reason of the last switch in the history file of tli.
func historyReason(t *testing.T, n *tapnode.Node, tli string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(n.DataDir(), "pg_wal", tli+".history"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	f := strings.SplitN(lines[len(lines)-1], "\t", 3)
	return f[len(f)-1]
}

func targetPromoted(t *testing.T, n *tapnode.Node) {
	t.Helper()
	if !n.PollQueryUntil("postgres", "select pg_is_in_recovery()", "f") {
		t.Fatalf("recovery does not end:\n%s", n.LogFrom(0))
	}
}

func walTargetPromote(t *testing.T, p targetPoints, node targetNode) {
	const all = "1 2 3 4 5 6 7 8"
	for _, c := range []struct{ name, conf, rows, log, reason string }{
		{"immediate", "recovery_target = 'immediate'", "1", "recovery stopping after reaching consistency", "^reached consistency$"},
		{"xid", "recovery_target_xid = '" + p.xid2 + "'", "1 2", "recovery stopping after commit of transaction " + p.xid2, "^after transaction " + p.xid2 + "$"},
		{"xid exclusive", "recovery_target_inclusive = off\nrecovery_target_xid = '" + p.xid2 + "'", "1", "recovery stopping before commit of transaction " + p.xid2, "^before transaction " + p.xid2 + "$"},
		{"lsn", "recovery_target_lsn = '" + p.lsn3 + "'", "1 2 3", `recovery stopping after WAL location (LSN) "`, "^after LSN [0-9A-F]+/[0-9A-F]+$"},
		{"lsn exclusive", "recovery_target_inclusive = off\nrecovery_target_lsn = '" + p.lsn3 + "'", "1 2 3", `recovery stopping before WAL location (LSN) "`, "^before LSN [0-9A-F]+/[0-9A-F]+$"},
		{"name", "recovery_target_name = 'rp'", "1 2 3", `recovery stopping at restore point "rp", time `, `^at restore point "rp"$`},
		{"time", "recovery_target_time = '" + p.time4 + "'", "1 2 3 4", "recovery stopping before commit of transaction ", `^before 20\d\d-\d\d-\d\d `},
		{"prepared", "recovery_target_xid = '" + p.xid6 + "'", "1 2 3 4 5 6 7", "recovery stopping after commit of transaction " + p.xid6, "^after transaction " + p.xid6 + "$"},
		{"prepared exclusive", "recovery_target_inclusive = off\nrecovery_target_xid = '" + p.xid6 + "'", "1 2 3 4 5 7", "recovery stopping before commit of transaction " + p.xid6, "^before transaction " + p.xid6 + "$"},
		{"none", "", all, "", "^no recovery target specified$"},
	} {
		for _, split := range []bool{false, true} {
			name := c.name
			if split {
				name += ", rest archived"
			}
			t.Run(name, func(t *testing.T) {
				n := node(t, p.bkp, false, split, c.conf, "recovery_target_action = promote")
				n.Start()
				targetPromoted(t, n)
				if got := n.SafePSQL("postgres", targetRows); got != c.rows {
					t.Errorf("rows %s, want %s", got, c.rows)
				}
				if log := strings.ReplaceAll(n.LogFrom(0), `\"`, `"`); !strings.Contains(log, c.log) {
					t.Errorf("the log does not contain %q:\n%s", c.log, log)
				}
				if got := historyReason(t, n, "00000002"); !regexp.MustCompile(c.reason).MatchString(got) {
					t.Errorf("history: %q, want %s", got, c.reason)
				}
				rows := c.rows
				if c.name == "prepared exclusive" {
					n.SafePSQL("postgres", "commit prepared 'p6'")
					rows = "1 2 3 4 5 6 7"
				}
				// The WAL of the first timeline behind the target is not read again.
				n.SafePSQL("postgres", "insert into tg values (9)")
				n.Crash()
				n.Start()
				if got := n.SafePSQL("postgres", targetRows); got != rows+" 9" {
					t.Errorf("after a crash: rows %s, want %s 9", got, rows)
				}
			})
		}
	}
}

// walTargetPause: the server takes connections until it is resumed.
func walTargetPause(t *testing.T, p targetPoints, node targetNode) {
	for _, standby := range []bool{false, true} {
		for _, how := range []string{"resume", "promote"} {
			t.Run(fmt.Sprintf("standby %v, %s", standby, how), func(t *testing.T) {
				n := node(t, p.bkp, standby, false, "recovery_target_xid = '"+p.xid2+"'") // pause is the default
				n.Start()
				if !n.PollQueryUntil("postgres", "select pg_get_wal_replay_pause_state()", "paused") {
					t.Fatalf("not paused:\n%s", n.LogFrom(0))
				}
				if got := n.SafePSQL("postgres", "select pg_is_in_recovery(), ("+targetRows+")"); got != "t|1 2" {
					t.Errorf("paused: %s", got)
				}
				if out, err := n.PSQL("postgres", "insert into tg values (0)"); err == nil || !strings.Contains(out+err.Error(), "read-only transaction") {
					t.Errorf("insert while paused: %s %v", out, err)
				}
				if !strings.Contains(n.LogFrom(0), "pausing at the end of recovery") {
					t.Errorf("log:\n%s", n.LogFrom(0))
				}
				// A restart ends at the same place.
				n.Restart()
				if !n.PollQueryUntil("postgres", "select pg_get_wal_replay_pause_state()", "paused") {
					t.Fatalf("not paused after a restart:\n%s", n.LogFrom(0))
				}
				if how == "resume" {
					n.SafePSQL("postgres", "select pg_wal_replay_resume()")
				} else {
					n.SafePSQL("postgres", "select pg_promote()")
				}
				targetPromoted(t, n)
				n.SafePSQL("postgres", "insert into tg values (9)")
				if got := historyReason(t, n, "00000002"); got != "after transaction "+p.xid2 {
					t.Errorf("history: %q", got)
				}
				n.Crash()
				n.Start()
				if got := n.SafePSQL("postgres", targetRows); got != "1 2 9" {
					t.Errorf("rows %s", got)
				}
				for _, s := range []string{"recovery.signal", "standby.signal"} {
					if _, err := os.Stat(filepath.Join(n.DataDir(), s)); err == nil {
						t.Errorf("%s is still there", s)
					}
				}
			})
		}
	}
}

// walTargetShutdown: nothing is written to pg_wal, so that a later start can go on.
func walTargetShutdown(t *testing.T, p targetPoints, node targetNode) {
	sums := func(n *tapnode.Node) string {
		var out strings.Builder
		for _, s := range walSegments(t, filepath.Join(n.DataDir(), "pg_wal")) {
			b, err := os.ReadFile(s)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %x\n", filepath.Base(s), md5.Sum(b))
		}
		return out.String()
	}
	for _, c := range []struct {
		name    string
		standby bool
		conf    string
	}{
		{"recovery", false, "recovery_target_action = shutdown"},
		{"standby", true, "recovery_target_action = shutdown"},
		{"hot_standby off", false, "hot_standby = off"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := node(t, p.bkp, c.standby, false, c.conf, "recovery_target_xid = '"+p.xid2+"'")
			before := sums(n)
			for range 2 {
				if log := startToExit(t, n); !strings.Contains(log, "shutdown at recovery target") {
					t.Errorf("log:\n%s", log)
				}
			}
			if got := sums(n); got != before {
				t.Errorf("pg_wal has changed:\n%s\nwas\n%s", got, before)
			}
			n.AppendConf("recovery_target_inclusive = off")
			if log := startToExit(t, n); !strings.Contains(log, targetEarly) {
				t.Errorf("an earlier target: the log does not contain %q:\n%s", targetEarly, log)
			}
			n.AppendConf("recovery_target_inclusive = on\nhot_standby = on\nrecovery_target_action = promote\nrecovery_target_xid = '" + p.xid6 + "'")
			n.Start()
			targetPromoted(t, n)
			if got := n.SafePSQL("postgres", targetRows); got != "1 2 3 4 5 6 7" {
				t.Errorf("rows %s", got)
			}
		})
	}
}

func walTargetFatal(t *testing.T, primary *tapnode.Node, p targetPoints, node targetNode) {
	const early, never = targetEarly, "recovery ended before configured recovery target was reached"
	run := func(name, bkp, want string, standby bool, conf string) {
		t.Run(name, func(t *testing.T) {
			n := node(t, bkp, standby, false, conf, "recovery_target_action = promote")
			if log := startToExit(t, n); !strings.Contains(log, want) {
				t.Errorf("the log does not contain %q:\n%s", want, log)
			}
			if _, err := os.Stat(filepath.Join(n.DataDir(), "pg_wal", "00000002.history")); err == nil {
				t.Error("there is a new timeline")
			}
		})
	}
	run("in the backup", p.bkp, early, false, "recovery_target_lsn = '"+p.backupLSN+"'")
	run("in the backup, standby", p.bkp, early, true, "recovery_target_lsn = '"+p.backupLSN+"'")
	run("no such name", p.bkp, never, false, "recovery_target_name = 'none'")
	t.Run("promotion in front of the target", func(t *testing.T) {
		n := node(t, p.bkp, true, false, "recovery_target_name = 'none'")
		n.Start()
		if !n.PollQueryUntil("postgres", targetRows, "1 2 3 4 5 6 7 8") {
			t.Fatalf("log:\n%s", n.LogFrom(0))
		}
		_, _ = n.PSQL("postgres", "select pg_promote(false)")
		for i := 0; ; i++ {
			if _, err := os.Stat(filepath.Join(n.DataDir(), "postmaster.pid")); err != nil {
				break
			}
			if i == 300 {
				t.Fatalf("the server runs:\n%s", n.LogFrom(0))
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !strings.Contains(n.LogFrom(0), never) {
			t.Errorf("the log does not contain %q:\n%s", never, n.LogFrom(0))
		}
		if _, err := os.Stat(filepath.Join(n.DataDir(), "pg_wal", "00000002.history")); err == nil {
			t.Error("there is a new timeline")
		}
	})
	// All WAL of a server that crashed as a primary is needed.
	xid := strings.TrimSpace(primary.SafePSQL("postgres", "begin; insert into tg values (9); select pg_current_xact_id(); commit"))
	primary.SafePSQL("postgres", "insert into tg values (10)")
	primary.Crash()
	crashed := primary.BackupFsCold("crashed")
	run("crashed", crashed, early, false, "recovery_target_xid = '"+xid+"'")
	run("crashed, immediate", crashed, never, false, "recovery_target = 'immediate'")
}

// walTargetLabel: pg_control of the backup has a later checkpoint than
// backup_label, and all WAL is in the archive. A crash after the pages were
// changed must not lose what lies between the two.
func walTargetLabel(t *testing.T, p targetPoints, node targetNode) {
	n := node(t, p.bkp, false, true, "recovery_target_xid = '"+p.xid6+"'")
	for _, s := range walSegments(t, filepath.Join(n.DataDir(), "pg_wal")) {
		if err := os.Remove(s); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(t, p.control, filepath.Join(n.DataDir(), "global", "pg_control"))
	n.Start()
	for _, when := range []string{"at first", "after a crash"} {
		if !n.PollQueryUntil("postgres", "select pg_get_wal_replay_pause_state()", "paused") {
			t.Fatalf("not paused:\n%s", n.LogFrom(0))
		}
		if got := n.SafePSQL("postgres", targetRows); got != "1 2 3 4 5 6 7" {
			t.Errorf("%s: rows %s", when, got)
		}
		n.Crash()
		n.Start()
	}
}

// walTargetTimeline: pg_wal has two timelines.
func walTargetTimeline(t *testing.T, p targetPoints, node targetNode) {
	fork := node(t, p.bkp, false, false, "recovery_target_xid = '"+p.xid2+"'\nrecovery_target_action = promote\nwal_keep_size = 1GB")
	fork.Start()
	targetPromoted(t, fork)
	fork.SafePSQL("postgres", "insert into tg values (20)")
	fork.SafePSQL("postgres", "select pg_switch_wal()")
	fork.SafePSQL("postgres", "insert into tg values (21)")
	fork.Stop("fast")
	for _, standby := range []bool{false, true} {
		for _, c := range []struct{ name, conf, rows, parents string }{
			{"1", "recovery_target_timeline = 1\nrecovery_target_xid = '" + p.xid6 + "'", "1 2 3 4 5 6 7", "1"},
			{"current", "recovery_target_timeline = current\nrecovery_target_lsn = '" + p.lsn3 + "'", "1 2 3", "1"},
			{"latest", "recovery_target_xid = '" + p.xid2 + "'\nrecovery_target_inclusive = off", "1", "1 2"},
			{"latest, no target", "", "1 2 20 21", "1 2"},
			{"latest, segment missing", "", "1 2 3 4", "1 2"}, // of the other timeline then
		} {
			t.Run(fmt.Sprintf("%s, standby %v", c.name, standby), func(t *testing.T) {
				n := node(t, p.bkp, standby, false, c.conf, "recovery_target_action = promote")
				files, err := filepath.Glob(filepath.Join(fork.DataDir(), "pg_wal", "00000002*"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.HasSuffix(c.name, "missing") {
					files = append(files[:1], files[2:]...) // behind the history file
				}
				for _, f := range files {
					copyFile(t, f, filepath.Join(n.DataDir(), "pg_wal", filepath.Base(f)))
				}
				n.Start()
				if standby && c.conf == "" {
					if !n.PollQueryUntil("postgres", targetRows, c.rows) {
						t.Fatalf("log:\n%s", n.LogFrom(0))
					}
					n.Promote()
				}
				targetPromoted(t, n)
				n.SafePSQL("postgres", "insert into tg values (99)")
				n.Crash()
				n.Start()
				if got := n.SafePSQL("postgres", targetRows); got != c.rows+" 99" {
					t.Errorf("rows %s, want %s 99", got, c.rows)
				}
				b, err := os.ReadFile(filepath.Join(n.DataDir(), "pg_wal", "00000003.history"))
				if err != nil {
					t.Fatal(err)
				}
				var parents []string
				for _, l := range strings.Split(string(b), "\n") {
					if tli, _, ok := strings.Cut(l, "\t"); ok {
						parents = append(parents, tli)
					}
				}
				if got := strings.Join(parents, " "); got != c.parents {
					t.Errorf("history:\n%s\nwant the timelines %s", b, c.parents)
				}
			})
		}
	}
}

// walTargetRunning: a transaction that runs when a standby is promoted is
// aborted there, and its number is not given to another one.
func walTargetRunning(t *testing.T, primary, standby *tapnode.Node) {
	standby.Start()
	session := primary.BackgroundPSQL("postgres", true)
	session.QuerySafe("begin; insert into tg values (100)")
	primary.SafePSQL("postgres", "select pg_switch_wal()")
	waitForCatchup(t, primary, standby)
	standby.Promote()
	targetPromoted(t, standby)
	_ = session.Quit()
	const want = "1 2 3 4 5 6 7 8 101"
	standby.SafePSQL("postgres", "insert into tg values (101)")
	if got := standby.SafePSQL("postgres", targetRows); got != want {
		t.Errorf("rows %s, want %s", got, want)
	}
	standby.Crash()
	standby.Start()
	if got := standby.SafePSQL("postgres", targetRows); got != want {
		t.Errorf("after a crash: rows %s, want %s", got, want)
	}
}
