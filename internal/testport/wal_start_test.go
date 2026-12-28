package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WALStart compares with PostgreSQL where a start reads the WAL from
// and where it ends (docs/design/postgres-fdw/21-reading-wal.md).
func TestPort_WALStart(t *testing.T) {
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
			primary.EnableArchiving()
			primary.AppendConf("wal_level = replica")
			primary.AppendConf("autovacuum = off")
			primary.AppendConf("checkpoint_timeout = 1h")
			primary.Start()
			start := func(t *testing.T, bkp string) *tapnode.Node {
				n := f.from(t, repo, "node", primary, bkp, false)
				n.AppendConf("archive_mode = off")
				return n
			}
			t.Run("label", func(t *testing.T) { walStartLabel(t, primary, start) })
			t.Run("archive", func(t *testing.T) { walStartArchive(t, primary, start) })
			t.Run("standby", func(t *testing.T) { walStartStandbyBackup(t, primary, start) })
			t.Run("segments", func(t *testing.T) { walStartSegments(t, primary, start) })
		})
	}
}

func walCopyDir(t *testing.T, src, dst string) {
	t.Helper()
	if out, err := exec.Command("cp", "-a", src, dst).CombinedOutput(); err != nil {
		t.Fatalf("copy %s: %v\n%s", src, err, out)
	}
}

func walSegments(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, strings.Repeat("[0-9A-F]", 24)))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

// walStartLabel: pg_control is copied last and names a checkpoint later than
// that of the backup_label. Without a signal file the start is at the label.
func walStartLabel(t *testing.T, primary *tapnode.Node, start func(*testing.T, string) *tapnode.Node) {
	primary.SafePSQL("postgres", "create table l0 (a int); insert into l0 select generate_series(1, 1000)")
	psql := primary.BackgroundPSQL("postgres", true)
	psql.QuerySafe("SET client_min_messages TO WARNING")
	psql.QuerySafe("select pg_backup_start('l', true)")
	bkp := filepath.Join(t.TempDir(), "backup")
	walCopyDir(t, primary.DataDir(), bkp)
	for _, f := range []string{"postmaster.pid", "postmaster.opts", "pg_wal"} {
		_ = os.RemoveAll(filepath.Join(bkp, f))
	}
	if err := os.MkdirAll(filepath.Join(bkp, "pg_wal", "archive_status"), 0o700); err != nil {
		t.Fatal(err)
	}
	primary.SafePSQL("postgres", "create table l1 (a int); insert into l1 select generate_series(1, 1000); update l0 set a = a + 1; checkpoint")
	primary.SafePSQL("postgres", "select pg_switch_wal()")
	primary.SafePSQL("postgres", "insert into l1 select generate_series(1, 500)")
	copyFile(t, filepath.Join(primary.DataDir(), "global", "pg_control"), filepath.Join(bkp, "global", "pg_control"))
	label := psql.QuerySafe("select labelfile from pg_backup_stop()")
	_ = psql.Quit()
	if err := os.WriteFile(filepath.Join(bkp, "backup_label"), []byte(label+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("no WAL", func(t *testing.T) {
		n := start(t, bkp)
		if !n.StartExpectExit(60 * time.Second) {
			t.Fatal("the server started")
		}
		for _, want := range []string{"could not locate required checkpoint record at ", "or \"" + n.DataDir() + "/standby.signal\" and add required recovery options."} {
			if !strings.Contains(strings.ReplaceAll(n.LogFrom(0), `\"`, `"`), want) {
				t.Errorf("the log does not contain %q:\n%s", want, n.LogFrom(0))
			}
		}
		if _, err := os.Stat(filepath.Join(n.DataDir(), "backup_label")); err != nil {
			t.Error("backup_label is gone: ", err)
		}
	})
	segments := walSegments(t, primary.ArchiveDir())
	for _, s := range segments {
		copyFile(t, s, filepath.Join(bkp, "pg_wal", filepath.Base(s)))
	}
	t.Run("all WAL", func(t *testing.T) {
		n := start(t, bkp)
		n.Start()
		for range 2 {
			if got := n.SafePSQL("postgres", "select (select count(*) from l1), (select sum(a) from l0)"); got != "1500|501500" {
				t.Errorf("got %s", got)
			}
			n.Restart()
		}
		if !strings.Contains(n.LogFrom(0), "starting backup recovery with redo LSN") {
			t.Error("the label was not used")
		}
		if _, err := os.Stat(filepath.Join(n.DataDir(), "backup_label.old")); err != nil {
			t.Error(err)
		}
	})
	t.Run("no end", func(t *testing.T) {
		// The last segment has the end of the backup.
		if err := os.Remove(filepath.Join(bkp, "pg_wal", filepath.Base(segments[len(segments)-1]))); err != nil {
			t.Fatal(err)
		}
		n := start(t, bkp)
		for range 2 {
			if !n.StartExpectExit(60 * time.Second) {
				t.Fatal("the server started")
			}
			if !strings.Contains(n.LogFrom(0), "WAL ends before end of online backup") {
				t.Errorf("log:\n%s", n.LogFrom(0))
			}
		}
	})
}

// walStartArchive: the segments come one by one, and records go on from one
// to the next.
func walStartArchive(t *testing.T, primary *tapnode.Node, start func(*testing.T, string) *tapnode.Node) {
	primary.SafePSQL("postgres", "create table ar (a int, b text)")
	bkp := primary.Backup("archive")
	primary.SafePSQL("postgres", "insert into ar select g, repeat(md5(g::text), 30) from generate_series(1, 60000) g")
	want := primary.SafePSQL("postgres", "select count(*), sum(a), md5(string_agg(md5(b), '' order by a)) from ar")
	segment := primary.SafePSQL("postgres", "select pg_walfile_name(pg_switch_wal())")
	if !primary.PollQueryUntil("postgres", "select last_archived_wal >= '"+segment+"' from pg_stat_archiver", "t") {
		t.Fatal("the segment is not archived")
	}
	n := start(t, bkp)
	n.EnableRestoring(primary, false)
	n.Start()
	// The last record of the archive is a segment switch.
	history, err := os.ReadFile(filepath.Join(n.DataDir(), "pg_wal", "00000002.history"))
	if err != nil {
		t.Fatal(err)
	}
	if f := strings.Fields(string(history)); len(f) < 2 || !strings.HasSuffix(f[1], "000000") {
		t.Errorf("the timeline does not begin with a segment: %s", history)
	}
	if !n.PollQueryUntil("postgres", "select pg_is_in_recovery()", "f") {
		t.Fatal("recovery does not end")
	}
	if got := n.SafePSQL("postgres", "select count(*), sum(a), md5(string_agg(md5(b), '' order by a)) from ar"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", "select count(*) from ar"); got != "60000" {
		t.Errorf("after a restart: %s", got)
	}
}

// walStartSegments: after a crash, segments in front of the redo point do not
// matter, and one missing behind it is the end of the WAL.
func walStartSegments(t *testing.T, primary *tapnode.Node, start func(*testing.T, string) *tapnode.Node) {
	primary.SafePSQL("postgres", "create table s (a int); insert into s values (1)")
	primary.SafePSQL("postgres", "select pg_switch_wal()")
	primary.SafePSQL("postgres", "checkpoint")
	redo := primary.SafePSQL("postgres", "select pg_walfile_name(redo_lsn) from pg_control_checkpoint()")
	for _, v := range []string{"2", "3", "4"} {
		primary.SafePSQL("postgres", "insert into s values ("+v+")")
		primary.SafePSQL("postgres", "select pg_switch_wal()")
	}
	primary.Crash()
	bkp := primary.BackupFsCold("segments")
	primary.Start()
	wal := filepath.Join(bkp, "pg_wal")
	var before, behind []string
	for _, s := range walSegments(t, wal) {
		if filepath.Base(s) < redo {
			before = append(before, s)
		} else if filepath.Base(s) > redo {
			behind = append(behind, s)
		}
	}
	for _, s := range before {
		if err := os.Remove(s); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("old ones missing", func(t *testing.T) {
		n := start(t, bkp)
		n.Start()
		if got := n.SafePSQL("postgres", "select string_agg(a::text, ' ' order by a) from s"); got != "1 2 3 4" {
			t.Errorf("got %s", got)
		}
	})
	t.Run("gap", func(t *testing.T) {
		// Behind the redo segment: 3, 4.
		if err := os.Remove(behind[1]); err != nil {
			t.Fatal(err)
		}
		n := start(t, bkp)
		n.Start()
		if got := n.SafePSQL("postgres", "select string_agg(a::text, ' ' order by a) from s"); got != "1 2 3" {
			t.Errorf("got %s", got)
		}
		n.SafePSQL("postgres", "insert into s values (5)")
		n.Crash()
		n.Start()
		if got := n.SafePSQL("postgres", "select string_agg(a::text, ' ' order by a) from s"); got != "1 2 3 5" {
			t.Errorf("after a second crash: %s", got)
		}
	})
	t.Run("redo segment in the archive", func(t *testing.T) {
		// Only the last segment is in pg_wal of a server that was in archive
		// recovery. (After a crash as a primary PostgreSQL wants the redo
		// point in pg_wal.)
		if err := control.UpdateControlFile(bkp, func(cd *control.ControlFileData) {
			cd.State = control.DBStateInArchiveRecovery
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = cd.CheckPoint, 1
		}); err != nil {
			t.Fatal(err)
		}
		for _, s := range walSegments(t, wal) {
			if s != behind[len(behind)-1] {
				if err := os.Remove(s); err != nil {
					t.Fatal(err)
				}
			}
		}
		n := start(t, bkp)
		n.EnableRestoring(primary, false)
		n.Start()
		if got := n.SafePSQL("postgres", "select string_agg(a::text, ' ' order by a) from s"); got != "1 2 3 4" {
			t.Errorf("got %s", got)
		}
	})
	t.Run("no checkpoint record", func(t *testing.T) {
		if err := control.UpdateControlFile(bkp, func(cd *control.ControlFileData) {
			cd.State = control.DBStateInProduction
			cd.MinRecoveryPoint, cd.MinRecoveryPointTLI = 0, 0
		}); err != nil {
			t.Fatal(err)
		}
		for _, s := range walSegments(t, wal) {
			if err := os.Remove(s); err != nil {
				t.Fatal(err)
			}
		}
		n := start(t, bkp)
		if !n.StartExpectExit(60 * time.Second) {
			t.Fatal("the server started")
		}
		if !strings.Contains(n.LogFrom(0), "could not locate a valid checkpoint record at ") {
			t.Errorf("log:\n%s", n.LogFrom(0))
		}
	})
}

// walStartStandbyBackup: a standby writes no record for the end of a backup;
// pg_control has the position.
func walStartStandbyBackup(t *testing.T, primary *tapnode.Node, start func(*testing.T, string) *tapnode.Node) {
	primary.SafePSQL("postgres", "create table sb (a int); insert into sb select generate_series(1, 1000)")
	standby := start(t, primary.Backup("for_standby"))
	standby.EnableStreaming(primary)
	standby.Start()
	waitForCatchup(t, primary, standby)
	bkp := standby.Backup("from_standby")
	label, err := os.ReadFile(filepath.Join(bkp, "backup_label"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(label), "BACKUP FROM: standby\n") {
		t.Errorf("label:\n%s", label)
	}
	standby.Stop(tapnode.StopFast)
	// pg_basebackup has the WAL in pg_wal.
	n := start(t, bkp)
	n.Start()
	n.Restart()
	if got := n.SafePSQL("postgres", "select count(*) from sb"); got != "1000" {
		t.Errorf("got %s", got)
	}
	n.Stop(tapnode.StopFast)
	if err := control.UpdateControlFile(bkp, func(cd *control.ControlFileData) {
		cd.State = control.DBStateInProduction
	}); err != nil {
		t.Fatal(err)
	}
	n = start(t, bkp)
	if !n.StartExpectExit(60 * time.Second) {
		t.Fatal("the server started")
	}
	if !strings.Contains(n.LogFrom(0), "backup_label contains data inconsistent with control file") {
		t.Errorf("log:\n%s", n.LogFrom(0))
	}
}
