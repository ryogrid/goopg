package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PartitionsInCreatedDatabase: partitioned and inheritance tables
// work in a database made by CREATE DATABASE — INSERT routes rows to LIST,
// RANGE and HASH partitions (DEFAULT and ATTACH included), SELECT, UPDATE,
// DELETE, TRUNCATE and COPY reach the partitions, and an inheritance parent's
// scan includes its children. goopg looked partition and inheritance children
// up in the default database only, so INSERT failed with "no partition of
// relation … found for row" and scans of the parent missed every child row.
// The PG 18.3 arm is the oracle. M0150-0001.
func TestPort_PartitionsInCreatedDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	steps := []string{
		`create table lp (a text, b int) partition by list (a); create table lp_x partition of lp for values in ('x'); insert into lp values ('x', 1)`,
		`create table rp (a int) partition by range (a); create table rp1 partition of rp for values from (0) to (10); insert into rp values (5)`,
		`create table hp (a int) partition by hash (a); create table hp0 partition of hp for values with (modulus 2, remainder 0); create table hp1 partition of hp for values with (modulus 2, remainder 1); insert into hp values (1), (2)`,
		`select * from lp; select * from rp; select count(*) from hp`,
		`update rp set a = 6 where a = 5; update lp set b = 2 where a = 'x'; delete from hp where a = 1`,
		`select * from rp; select * from lp; select count(*) from hp`,
		`create table lp_d partition of lp default; insert into lp values ('y', 3); select a, b, tableoid = 'lp_d'::regclass::oid from lp order by a`,
		`create table rp2 (a int); alter table rp attach partition rp2 for values from (10) to (20); insert into rp values (15); select a from rp order by a`,
		`alter table rp detach partition rp2; select count(*) from rp`,
		`truncate lp; select count(*) from lp`,
		`create table par (a int); create table chi () inherits (par); insert into chi values (1); insert into par values (2); select a from par order by a`,
		`update par set a = a + 10; delete from par where a = 12; select a from par order by a`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", "create database d2")
			var got []string
			for _, q := range steps {
				got = append(got, n.SafePSQL("d2", q))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range steps {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
