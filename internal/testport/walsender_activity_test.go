package testport

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WalsenderActivity runs the same steps on goopg and on PG 18.3: a
// replication connection has a pg_stat_activity row with backend_type
// walsender from its startup on. A physical one has no database, is idle
// until it runs a command, and has no transaction or xmin; while it streams,
// its pid is the one in pg_stat_replication and in the slot's active_pid,
// and the row goes away when it disconnects. recovery/t/019_replslot_limit.pl
// finds the walsender this way (assertion 17). M0149-0078c.
func TestPort_WalsenderActivity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server walsender test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := tapnode.BinDir(repo)
	for _, tc := range []struct {
		name string
		node func(t *testing.T, name string) *tapnode.Node
	}{
		{"goopg", func(t *testing.T, n string) *tapnode.Node { return tapnode.NewGoopg(t, repo, n) }},
		{"pg18", func(t *testing.T, n string) *tapnode.Node { return tapnode.NewPG(t, repo, n) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := tc.node(t, "primary")
			node.AppendConf("wal_level = replica")
			node.Start()
			node.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('ws1')")
			conn := "host=" + node.Host() + " port=" + node.Port() + " user=postgres"

			// An idle replication connection: psql waits on its open stdin.
			idle := exec.Command(filepath.Join(bin, "psql"), conn+" replication=true application_name=ws_idle", "-qAt")
			stdin, err := idle.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := idle.Start(); err != nil {
				t.Fatal(err)
			}
			q := "SELECT " + `concat_ws(':', backend_type, coalesce(datname, 'null'), state, xact_start IS NULL, backend_xid IS NULL, backend_xmin IS NULL, query) FROM pg_stat_activity WHERE application_name = 'ws_idle'`
			if !node.PollQueryUntil("postgres", q, "walsender:null:idle:t:t:t:") {
				t.Errorf("idle walsender row: %q", node.SafePSQL("postgres", q))
			}
			_, _ = io.WriteString(stdin, "IDENTIFY_SYSTEM;\n")
			if !node.PollQueryUntil("postgres", q, "walsender:null:idle:t:t:t:IDENTIFY_SYSTEM;") {
				t.Errorf("walsender row after IDENTIFY_SYSTEM: %q", node.SafePSQL("postgres", q))
			}
			stdin.Close()
			_ = idle.Wait()

			// A streaming physical walsender.
			dir := t.TempDir()
			recv := exec.Command(filepath.Join(bin, "pg_receivewal"), "-d", conn+" application_name=ws_recv",
				"-D", dir, "-S", "ws1", "--no-loop")
			recv.Env = append(os.Environ(), "PGPASSWORD=")
			if err := recv.Start(); err != nil {
				t.Fatal(err)
			}
			stopped := false
			defer func() {
				if !stopped {
					_ = recv.Process.Kill()
					_ = recv.Wait()
				}
			}()
			same := `SELECT a.pid = r.pid AND a.pid = s.active_pid AND a.backend_type = 'walsender' AND a.state = 'active' AND a.query LIKE 'START_REPLICATION SLOT "ws1" %' FROM pg_stat_activity a, pg_stat_replication r, pg_replication_slots s WHERE a.application_name = 'ws_recv' AND r.application_name = 'ws_recv' AND s.slot_name = 'ws1'`
			if !node.PollQueryUntil("postgres", same, "t") {
				t.Errorf("streaming walsender: %q", node.SafePSQL("postgres", `SELECT pid, backend_type, state, query FROM pg_stat_activity WHERE application_name = 'ws_recv'`))
			}
			_ = recv.Process.Kill()
			_ = recv.Wait()
			stopped = true
			if !node.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'walsender'", "0") {
				t.Error("the walsender row stayed after the disconnect")
			}
		})
	}
}
