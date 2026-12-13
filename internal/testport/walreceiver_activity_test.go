package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WalreceiverActivity runs the same steps with a PG 18.3 standby and
// a goopg standby of a PG 18.3 primary: a streaming standby's
// pg_stat_activity has one walreceiver row whose pid is pg_stat_wal_receiver's.
// Like PG's auxiliary process it has no database, user, client or state, an
// empty query and application_name, and waits on Activity/WalReceiverMain.
// The row is gone once the standby is promoted.
// recovery/t/019_replslot_limit.pl reads its pid (assertion 18). M0149-0078f.
func TestPort_WalreceiverActivity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server walreceiver test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name    string
		standby func(t *testing.T, primary *tapnode.Node, backup string) *tapnode.Node
	}{
		{"pg18-standby", func(t *testing.T, p *tapnode.Node, b string) *tapnode.Node {
			return tapnode.InitFromBackupPG(t, repo, "standby", p, b, true)
		}},
		{"goopg-standby", func(t *testing.T, p *tapnode.Node, b string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, "standby", p, b, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := tapnode.NewPG(t, repo, "primary")
			primary.AppendConf("wal_level = replica")
			primary.Start()
			backup := primary.Backup("b")
			standby := tc.standby(t, primary, backup)
			standby.Start()

			row := `SELECT concat_ws(':', datid IS NULL, datname IS NULL, usesysid IS NULL, usename IS NULL, client_addr IS NULL, client_port IS NULL, backend_start IS NOT NULL, state IS NULL, state_change IS NULL, xact_start IS NULL, backend_xid IS NULL, backend_xmin IS NULL, wait_event_type, wait_event, '[' || application_name || ']', '[' || query || ']') FROM pg_stat_activity WHERE backend_type = 'walreceiver'`
			want := "t:t:t:t:t:t:t:t:t:t:t:t:Activity:WalReceiverMain:[]:[]"
			if !standby.PollQueryUntil("postgres", row, want) {
				t.Errorf("walreceiver row = %q, want %q", standby.SafePSQL("postgres", row), want)
			}
			same := `SELECT a.pid = r.pid FROM pg_stat_activity a, pg_stat_wal_receiver r WHERE a.backend_type = 'walreceiver'`
			if got := standby.SafePSQL("postgres", same); got != "t" {
				t.Errorf("walreceiver pid = pg_stat_wal_receiver.pid: %q, want t", got)
			}
			standby.Promote()
			if !standby.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'walreceiver'", "0") {
				t.Error("the walreceiver row stayed after the promotion")
			}
		})
	}
}
