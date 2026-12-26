package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestFlattenPulledBodyTreeAdmitsCTELeaf pins M0145-0008ac's promotion of
// M0145-0011 scope (c): the pulled body's flat splice admits a `*CTEScan` leaf
// unconditionally, as PG treats a CTE reference in a sublink body as a base rel
// of the pulled-up jointree. The splice must carry the CTE leaf itself, not a
// substitute: the seam binds and prices it from its plan (M0145-0013).
func TestFlattenPulledBodyTreeAdmitsCTELeaf(t *testing.T) {
	cat := catalog.NewInMemory()
	tbl, err := cat.CreateTable(parser.ObjectName{Name: "pcl_t"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan := &SeqScan{Table: tbl, schema: tableSchema(tbl)}
	cteBody := &SeqScan{Table: tbl, schema: tableSchema(tbl)}
	cte := &CTEScan{Name: "c", Alias: "c", Child: cteBody, schema: tableSchema(tbl)}
	body := &Join{Type: JoinTypeInner, Left: scan, Right: cte}

	leaves, _, why, ok := flattenPulledBodyTree(body, 2)
	if !ok {
		t.Fatalf("flat splice declined a *CTEScan leaf: why=%q", why)
	}
	if len(leaves) != 2 {
		t.Fatalf("leaves = %d, want 2", len(leaves))
	}
	if _, isCTE := leaves[1].(*CTEScan); !isCTE {
		t.Fatalf("leaf 1 is %T, want *CTEScan — the splice must carry the CTE leaf itself, not a substitute", leaves[1])
	}
}

// TestFlattenPulledBodyTreeDerivedLeaf: any other item of the body's FROM is
// one leaf as it is.
func TestFlattenPulledBodyTreeDerivedLeaf(t *testing.T) {
	cat := catalog.NewInMemory()
	tbl, err := cat.CreateTable(parser.ObjectName{Name: "pcl_u"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan := &SeqScan{Table: tbl, schema: tableSchema(tbl)}
	filtered := &Filter{Child: &SeqScan{Table: tbl, schema: tableSchema(tbl)}}
	body := &Join{Type: JoinTypeInner, Left: scan, Right: filtered}

	leaves, _, why, ok := flattenPulledBodyTree(body, 2)
	if !ok || len(leaves) != 2 || leaves[1] != Node(filtered) {
		t.Fatalf("leaves = %v (%s), want the scan and the filtered scan", leaves, why)
	}
}
