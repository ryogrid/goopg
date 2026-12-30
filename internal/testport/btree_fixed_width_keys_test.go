package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BTreeIndexOnMacaddrLsnXid8Tid: CREATE INDEX (btree) on macaddr,
// macaddr8, pg_lsn, xid8 and tid works, and an index scan returns the rows in
// the order of the types' default operator classes (unsigned for pg_lsn and
// xid8), also backward and as an index-only scan. M0150-0043 found the five
// refused with 0A000. The expected values are PostgreSQL 18.3's.
func TestPort_BTreeIndexOnMacaddrLsnXid8Tid(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "fixedkeys")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE k (m macaddr UNIQUE, m8 macaddr8, l pg_lsn, x xid8, t tid);
CREATE INDEX ON k (m8); CREATE INDEX ON k (l); CREATE INDEX ON k (x); CREATE INDEX ON k (t);
INSERT INTO k VALUES ('08:00:2b:01:02:03', '08:00:2b:01:02:03:04:05', '0/10', '5', '(0,2)'),
 ('ff:00:00:00:00:00', 'ff:00:00:00:00:00:00:00', 'FFFFFFFF/0', '18446744073709551615', '(1,1)'),
 ('00:00:00:00:00:01', '00:00:00:00:00:00:00:01', '80000000/1', '9223372036854775808', '(0,10)');
VACUUM k`)
	const off = "SET enable_seqscan = off; SET enable_bitmapscan = off; "
	for _, c := range []struct{ q, want string }{
		{"SELECT string_agg(m::text, ' ') FROM (SELECT m FROM k WHERE m > '00:00:00:00:00:00' ORDER BY m) s", "00:00:00:00:00:01 08:00:2b:01:02:03 ff:00:00:00:00:00"},
		{"SELECT m FROM k WHERE m = '08-00-2b-01-02-03'", "08:00:2b:01:02:03"},
		{"SELECT string_agg(m8::text, ' ') FROM (SELECT m8 FROM k WHERE m8 > '00:00:00:00:00:00:00:00' ORDER BY m8 DESC) s", "ff:00:00:00:00:00:00:00 08:00:2b:01:02:03:04:05 00:00:00:00:00:00:00:01"},
		{"SELECT string_agg(l::text, ' ') FROM (SELECT l FROM k WHERE l >= '0/0' ORDER BY l) s", "0/10 80000000/1 FFFFFFFF/0"},
		{"SELECT string_agg(x::text, ' ') FROM (SELECT x FROM k WHERE x >= '0' ORDER BY x) s", "5 9223372036854775808 18446744073709551615"},
		{"SELECT string_agg(t::text, ' ') FROM (SELECT t FROM k WHERE t > '(0,2)' ORDER BY t DESC) s", "(1,1) (0,10)"},
	} {
		if got := n.SafePSQL("postgres", off+c.q); got != c.want {
			t.Errorf("%s: %q, want %q", c.q, got, c.want)
		}
	}
	if plan := n.SafePSQL("postgres", off+"EXPLAIN (COSTS OFF) SELECT x FROM k WHERE x >= '0' ORDER BY x"); !strings.Contains(plan, "Index Only Scan using k_x_idx") {
		t.Errorf("xid8 range scan plan:\n%s", plan)
	}
	if _, err := n.PSQL("postgres", "INSERT INTO k (m) VALUES ('08:00:2b:01:02:03')"); err == nil || !strings.Contains(err.Error(), "Key (m)=(08:00:2b:01:02:03) already exists") {
		t.Errorf("duplicate macaddr: %v", err)
	}
}
