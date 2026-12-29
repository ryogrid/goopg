package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ToastValues compares a script about out-of-line values with the
// output of PostgreSQL 18.3.
func TestPort_ToastValues(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "toast", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	compareScript(t, n.ConnStr(), "toast_values")
}

// TestPort_ToastAmcheckOtherDatabase checks a TOAST relation and its index in a
// database that is not the default one, by name and by OID.
func TestPort_ToastAmcheckOtherDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "toast")
	n.Start()
	defer n.Stop("fast")
	n.SafePSQL("postgres", "CREATE DATABASE other")
	for _, db := range []string{"postgres", "other"} {
		n.SafePSQL(db, `CREATE EXTENSION amcheck;
CREATE TABLE t (id int PRIMARY KEY, v text);
INSERT INTO t SELECT i, (SELECT string_agg(md5((i * 1000 + j)::text), '') FROM generate_series(1, 280) j) FROM generate_series(1, 20) i`)
		toast := n.SafePSQL(db, "SELECT 'pg_toast.pg_toast_' || 't'::regclass::oid")
		for _, q := range []string{
			"SELECT count(*) FROM verify_heapam('" + toast + "')",
			"SELECT count(*) FROM verify_heapam('" + toast + "'::regclass)",
			"SELECT count(*) FROM verify_heapam('t', check_toast => true)",
			"SELECT count(bt_index_check('" + toast + "_index')) - 1",
			"SELECT count(bt_index_parent_check('" + toast + "_index'::regclass, true)) - 1",
		} {
			if got := n.SafePSQL(db, q); got != "0" {
				t.Errorf("%s: %s = %s", db, q, got)
			}
		}
	}
}
