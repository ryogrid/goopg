package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_StatViewTimestamps: the time columns of the replication and
// activity statistics views are timestamptz, as in PostgreSQL's
// system_views.sql, and pg_stat_activity.xact_start is set for the backend's
// own query in an implicit transaction and equals now() in an explicit one.
// M0150-0096 found text columns and a NULL xact_start.
func TestPort_StatViewTimestamps(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "statviewts")
	n.Start()

	const types = `SELECT count(*) FILTER (WHERE format_type(a.atttypid, a.atttypmod) <> 'timestamp with time zone')
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
		WHERE (c.relname, a.attname) IN (('pg_stat_replication', 'backend_start'), ('pg_stat_replication', 'reply_time'),
			('pg_stat_wal_receiver', 'last_msg_send_time'), ('pg_stat_wal_receiver', 'last_msg_receipt_time'),
			('pg_stat_wal_receiver', 'latest_end_time'), ('pg_stat_subscription', 'latest_end_time'),
			('pg_stat_activity', 'backend_start'), ('pg_stat_activity', 'xact_start'), ('pg_stat_activity', 'query_start'))`
	if got := n.SafePSQL("postgres", types); got != "0" {
		t.Errorf("%s time columns are not timestamptz", got)
	}
	if got := n.SafePSQL("postgres", "SELECT xact_start IS NOT NULL AND xact_start <= query_start FROM pg_stat_activity WHERE pid = pg_backend_pid()"); got != "t" {
		t.Errorf("implicit transaction: xact_start check = %q", got)
	}
	if got := n.SafePSQL("postgres", "BEGIN; SELECT xact_start = now() FROM pg_stat_activity WHERE pid = pg_backend_pid(); COMMIT"); got != "t" {
		t.Errorf("explicit transaction: xact_start = now() is %q", got)
	}
}
