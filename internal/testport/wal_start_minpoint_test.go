package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WALStartMinRecoveryPoint: a standby that is killed must replay all
// that its files can have before it is consistent. The last record that changes
// files is a dropped table, which PostgreSQL covers at once too
// (docs/design/postgres-fdw/21-reading-wal.md).
func TestPort_WALStartMinRecoveryPoint(t *testing.T) {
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
			for _, c := range []string{"wal_level = replica", "max_wal_senders = 5", "wal_keep_size = 1GB", "autovacuum = off", "checkpoint_timeout = 1h"} {
				primary.AppendConf(c)
			}
			primary.Start()
			primary.SafePSQL("postgres", "create table tm (a int)")
			standby := f.from(t, repo, "standby", primary, primary.Backup("min"), true)
			standby.AppendConf("checkpoint_timeout = 1h")
			standby.Start()
			segments := []string{}
			for i := range 3 {
				primary.SafePSQL("postgres", fmt.Sprintf("insert into tm values (%d)", i))
				primary.SafePSQL("postgres", fmt.Sprintf("create table d%d (a int); drop table d%[1]d", i))
				segments = append(segments, primary.SafePSQL("postgres", "select pg_walfile_name(pg_switch_wal())"))
			}
			waitForCatchup(t, primary, standby)
			standby.Crash()
			primary.Stop("fast")
			killed := standby.BackupFsCold("killed")

			// All WAL is there, and the target is the consistent state.
			start := func(name, signal, conf string, without string) *tapnode.Node {
				n := f.from(t, repo, name, primary, killed, false)
				for _, s := range []string{"standby.signal", "postmaster.pid"} {
					_ = os.Remove(filepath.Join(n.DataDir(), s))
				}
				if err := os.WriteFile(filepath.Join(n.DataDir(), signal), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if without != "" {
					for _, s := range walSegments(t, filepath.Join(n.DataDir(), "pg_wal")) {
						if filepath.Base(s) >= without {
							if err := os.Remove(s); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				n.AppendConf("primary_conninfo = ''\nrestore_command = 'false'\nrecovery_target_action = promote\n" + conf)
				return n
			}
			n := start("immediate", "recovery.signal", "recovery_target = 'immediate'", "")
			n.Start()
			targetPromoted(t, n)
			if got := n.SafePSQL("postgres", "select string_agg(a::text, ' ' order by a) from tm"); got != "0 1 2" {
				t.Errorf("consistent with rows %q", got)
			}
			// The last segment is missing.
			n = start("short", "recovery.signal", "", segments[2])
			if log := startToExit(t, n); !strings.Contains(log, "WAL ends before consistent recovery point") {
				t.Errorf("log:\n%s", log)
			}
			// Another server was promoted before the end of what this one replayed.
			n = start("fork", "standby.signal", "", "")
			out, err := exec.Command("pg_controldata", "-D", n.DataDir()).Output()
			if err != nil {
				t.Fatal(err)
			}
			m := regexp.MustCompile(`Minimum recovery ending location: *([0-9A-F]+)/([0-9A-F]+)`).FindSubmatch(out)
			if m == nil {
				t.Fatalf("%s", out)
			}
			lo, err := strconv.ParseUint(string(m[2]), 16, 32)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(n.DataDir(), "pg_wal", "00000002.history"), fmt.Appendf(nil, "1\t%s/%X\ttest\n", m[1], lo-8), 0o600); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("requested timeline 2 does not contain minimum recovery point %s/%s on timeline 1", m[1], m[2])
			if log := startToExit(t, n); !strings.Contains(log, want) {
				t.Errorf("not %q in the log:\n%s", want, log)
			}
			archive := t.TempDir()
			n = start("standby2", "standby.signal", "restore_command = 'cp "+archive+"/%f %p'", segments[2])
			started := make(chan error, 1)
			go func() { started <- n.TryStart() }()
			time.Sleep(3 * time.Second)
			if out, err := n.PSQL("postgres", "select count(*) from tm"); err == nil {
				t.Errorf("a standby that is not consistent answers %s:\n%s", out, n.LogFrom(0))
			}
			copyFile(t, filepath.Join(killed, "pg_wal", segments[2]), filepath.Join(archive, segments[2]))
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			if !n.PollQueryUntil("postgres", "select count(*) from tm", "3") {
				t.Errorf("log:\n%s", n.LogFrom(0))
			}
		})
	}
}
