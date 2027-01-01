package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CtidOfPartitionsDMLSourcesAndSublinks: ctid is each row's TID for
// a partitioned table in a join (the leaf's), for the FROM / USING relation
// of UPDATE and DELETE (a filter on it picks the row) and for an outer
// relation read in a sublink, as in PostgreSQL. M0150-0064 found NULL in all
// three (UPDATE 0 where PG updates one row).
func TestPort_CtidOfPartitionsDMLSourcesAndSublinks(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "ctidjoin")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE p (id int) PARTITION BY RANGE (id);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10);
CREATE TABLE p2 PARTITION OF p FOR VALUES FROM (10) TO (20);
INSERT INTO p VALUES (1), (11);
CREATE TABLE a (id int); INSERT INTO a VALUES (1), (11), (5);
CREATE TABLE c (id int, z int); INSERT INTO c VALUES (1, 0), (11, 0), (5, 0);`)
	for _, c := range []struct{ q, want string }{
		{"SELECT string_agg(p.ctid::text || ':' || p.id, ' ' ORDER BY p.id) FROM p JOIN a USING (id)", "(0,1):1 (0,1):11"},
		{"SELECT string_agg((SELECT t.ctid)::text, ' ' ORDER BY t.id) FROM a t", "(0,1) (0,3) (0,2)"},
		{"UPDATE c SET z = 1 FROM a WHERE a.id = c.id AND a.ctid = '(0,2)' RETURNING c.id", "11"},
		{"DELETE FROM c USING a WHERE a.id = c.id AND a.ctid = '(0,3)' RETURNING c.id", "5"},
		{"SELECT string_agg(id || ':' || z, ' ' ORDER BY id) FROM c", "1:0 11:1"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
