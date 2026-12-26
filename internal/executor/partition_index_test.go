package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestLinkPartitionedIndexes: an earlier version stored no link between the
// indexes of a partitioned table and those of its partitions, and gave a
// partition created after a restart no index.
func TestLinkPartitionedIndexes(t *testing.T) {
	ctx, _, cleanup := newStorageFixture(t)
	defer cleanup()
	for _, ddl := range []string{
		"CREATE TABLE lp (id int PRIMARY KEY, v int) PARTITION BY RANGE (id)",
		"CREATE INDEX lpv ON lp (v)",
		"CREATE TABLE lp1 PARTITION OF lp FOR VALUES FROM (1) TO (10)",
		"CREATE TABLE lp2 PARTITION OF lp FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (id)",
		"CREATE TABLE lp21 PARTITION OF lp2 FOR VALUES FROM (10) TO (20)",
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	index := func(name string) *catalog.Index {
		t.Helper()
		idx, ok := im.LookupIndex(parser.ObjectName{Name: name})
		if !ok {
			t.Fatalf("no index %s", name)
		}
		return idx
	}
	links := map[string]string{"lp1_pkey": "lp_pkey", "lp2_pkey": "lp_pkey", "lp21_pkey": "lp2_pkey",
		"lp1_v_idx": "lpv", "lp2_v_idx": "lpv", "lp21_v_idx": "lp2_v_idx"}
	check := func(when string) {
		t.Helper()
		for child, parent := range links {
			if got, want := index(child).PartitionParentOID, index(parent).OID; got != want {
				t.Errorf("%s: parent of %s is %d, want %d", when, child, got, want)
			}
		}
	}
	check("created")
	for child := range links {
		index(child).PartitionParentOID = 0
	}
	if got := LinkPartitionedIndexes(im, catalog.DefaultDBOid); len(got) != 0 {
		t.Errorf("incomplete: %v", got)
	}
	check("linked")

	for child := range links {
		index(child).PartitionParentOID = 0
	}
	if err := im.DropIndex(parser.ObjectName{Name: "lp21_pkey"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(LinkPartitionedIndexes(im, catalog.DefaultDBOid), " "); got != "public.lp2_pkey (public.lp21)" {
		t.Errorf("incomplete: %q", got)
	}
	if !index("lp2_pkey").Invalid || !index("lp_pkey").Invalid || index("lpv").Invalid {
		t.Errorf("invalid: lp2_pkey %v, lp_pkey %v, lpv %v; want true, true, false",
			index("lp2_pkey").Invalid, index("lp_pkey").Invalid, index("lpv").Invalid)
	}

	// Neither a foreign key nor ON CONFLICT may rely on it.
	err := runDDL(t, ctx, "CREATE TABLE lq (id int REFERENCES lp)")
	if err == nil || !strings.Contains(err.Error(), `there is no primary key for referenced table "lp"`) {
		t.Errorf("foreign key to an incomplete primary key: %v", err)
	}
	if err := runDDL(t, ctx, "ALTER TABLE lp21 ADD PRIMARY KEY (id)"); err != nil {
		t.Fatal(err)
	}
	if err := runDDL(t, ctx, "ALTER INDEX lp2_pkey ATTACH PARTITION lp21_pkey"); err != nil {
		t.Fatal(err)
	}
	if index("lp2_pkey").Invalid || index("lp_pkey").Invalid {
		t.Error("still invalid after the last index was attached")
	}
}
