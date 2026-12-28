package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// restrictionEqualityPrefix binds a GAPLESS leading prefix of the index to the
// leaf's `col = const` conjuncts (btree amoptionalkey, build_index_paths): a
// bound second column behind an unbound first one is not an index qual, and a
// non-equality or boolean-constant conjunct never binds. M0145-0029 slice 1.
func TestRestrictionEqualityPrefix(t *testing.T) {
	cat := saopFixture(t)
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	var composite *catalog.Index
	for _, idx := range cat.IndexesOnTable(tbl) {
		if idx.Name == "idx_item_sk_flag" {
			composite = idx
		}
	}
	if composite == nil {
		t.Fatal("idx_item_sk_flag missing")
	}
	col := func(i int) *ColumnRef { return &ColumnRef{Index: i, Name: tbl.Columns[i].Name} }
	eqSK := &BinaryOp{Op: parser.OpEq, Left: col(0), Right: &IntegerConst{Value: 2}}
	eqFlag := &BinaryOp{Op: parser.OpEq, Left: &IntegerConst{Value: 7}, Right: col(2)} // const on the left
	gtSK := &BinaryOp{Op: parser.OpGt, Left: col(0), Right: &IntegerConst{Value: 2}}
	eqBool := &BinaryOp{Op: parser.OpEq, Left: col(0), Right: &BooleanConst{Value: true}}

	if got := restrictionEqualityPrefix(cat, tbl, composite, []Expr{eqFlag, eqSK}); len(got) != 2 ||
		got[0].indexCol != 0 || got[0].local != Expr(eqSK) || got[1].indexCol != 1 || got[1].local != Expr(eqFlag) {
		t.Fatalf("both columns bound: want [sk, flag] in index order, got %+v", got)
	}
	if got := restrictionEqualityPrefix(cat, tbl, composite, []Expr{eqFlag}); len(got) != 0 {
		t.Fatalf("second column alone must not bind (gapless prefix), got %d clauses", len(got))
	}
	if got := restrictionEqualityPrefix(cat, tbl, composite, []Expr{eqSK}); len(got) != 1 {
		t.Fatalf("leading column alone is a 1-column prefix, got %d clauses", len(got))
	}
	if got := restrictionEqualityPrefix(cat, tbl, composite, []Expr{gtSK, eqBool}); len(got) != 0 {
		t.Fatalf("range / boolean-constant conjuncts must not bind as equality keys, got %d", len(got))
	}
}

// The lowering reinstates the leaf's Filter WITHOUT the conjuncts the probe
// already applies (PG's qpqual excludes quals redundant with the index quals),
// omitting a wrapper that is left empty and keeping LeafLocal.
func TestRewrapLeafDroppingRemovesConsumedConjuncts(t *testing.T) {
	a := &BinaryOp{Op: parser.OpEq, Left: &ColumnRef{Index: 0}, Right: &IntegerConst{Value: 1}}
	b := &BinaryOp{Op: parser.OpGt, Left: &ColumnRef{Index: 1}, Right: &IntegerConst{Value: 5}}
	inner := &Filter{Child: &SeqScan{}, Predicate: &BinaryOp{Op: parser.OpAnd, Left: a, Right: b}, LeafLocal: true}
	outer := &Filter{Child: inner, Predicate: a, LeafLocal: true}
	scan := &IndexScan{}

	got := rewrapLeafDropping(outer, scan, map[Expr]bool{a: true})
	f, ok := got.(*Filter)
	if !ok || f.Child != Node(scan) || f.Predicate != Expr(b) || !f.LeafLocal {
		t.Fatalf("want one LeafLocal Filter{b} directly over the scan, got %T", got)
	}
	if got := rewrapLeafDropping(&Filter{Child: &SeqScan{}, Predicate: a}, scan, map[Expr]bool{a: true}); got != Node(scan) {
		t.Fatalf("a wrapper left empty must be omitted, got %T", got)
	}
}

// An index-only path over a FILTERED leaf keeps every local conjunct its
// equality prefix does not bind as the scan's Filter, as build_index_paths
// leaves non-index quals in the qpqual — provided the residual reads only
// covered columns (M0146-0019a; M0145-0029 slice 3 required every conjunct
// consumed).
func TestIndexOnlyResidualReadsCoveredColumnsOnly(t *testing.T) {
	cat := saopFixture(t)
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	byName := map[string]*catalog.Index{}
	for _, idx := range cat.IndexesOnTable(tbl) {
		byName[idx.Name] = idx
	}
	composite, pkey := byName["idx_item_sk_flag"], byName["item_pkey"]
	if composite == nil || pkey == nil {
		t.Fatal("fixture indexes missing")
	}
	schema := make(Schema, len(tbl.Columns))
	for i, c := range tbl.Columns {
		schema[i] = SchemaColumn{Name: c.Name}
	}
	col := func(i int) *ColumnRef { return &ColumnRef{Index: i, Name: tbl.Columns[i].Name} }
	eqSK := &BinaryOp{Op: parser.OpEq, Left: col(0), Right: &IntegerConst{Value: 2}}
	gtFlag := &BinaryOp{Op: parser.OpGt, Left: col(2), Right: &IntegerConst{Value: 7}}

	if got := restrictionEqualityPrefix(cat, tbl, composite, []Expr{eqSK, gtFlag}); len(got) != 1 || got[0].local != Expr(eqSK) {
		t.Fatalf("the composite binds i_item_sk = 2 only; got %d clauses", len(got))
	}
	both, _ := indexCoversColumns(cat, composite, []catalog.Column{tbl.Columns[0], tbl.Columns[2]})
	if !indexOnlyResidualAdmissible([]Expr{gtFlag}, schema, both) {
		t.Fatal("i_flag > 7 reads a covered column: want it kept as the Filter")
	}
	skOnly, _ := indexCoversColumns(cat, pkey, []catalog.Column{tbl.Columns[0]})
	if indexOnlyResidualAdmissible([]Expr{gtFlag}, schema, skOnly) {
		t.Fatal("i_flag is not in item_pkey: the residual cannot be evaluated over the narrowed row")
	}
}

// The index-only lowering turns the consumed clauses into the probe (Key for
// one, Keys for several — the executor pads a short prefix) and leaves no
// leaf Filter behind: every conjunct was an index qual, as PG's Index Only
// Scan with `Index Cond` and no Filter.
func TestIndexOnlyScanPlanCarriesIndexQuals(t *testing.T) {
	cat := saopFixture(t)
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	var composite *catalog.Index
	for _, idx := range cat.IndexesOnTable(tbl) {
		if idx.Name == "idx_item_sk_flag" {
			composite = idx
		}
	}
	schema := make(Schema, len(tbl.Columns))
	for i, c := range tbl.Columns {
		schema[i] = SchemaColumn{Name: c.Name}
	}
	col := func(i int) *ColumnRef { return &ColumnRef{Index: i, Name: tbl.Columns[i].Name} }
	eqSK := &BinaryOp{Op: parser.OpEq, Left: col(0), Right: &IntegerConst{Value: 2}}
	eqFlag := &BinaryOp{Op: parser.OpEq, Left: col(2), Right: &IntegerConst{Value: 7}}
	leaf := &Filter{Child: &SeqScan{Table: tbl, schema: schema},
		Predicate: &BinaryOp{Op: parser.OpAnd, Left: eqSK, Right: eqFlag}, LeafLocal: true}
	rel := newRelOptInfo(1, 1000, 32)
	rel.baseLeaf = leaf

	clauses := restrictionEqualityPrefix(cat, tbl, composite, extractFilterConjuncts(leaf))
	if len(clauses) != 2 {
		t.Fatalf("fixture: want 2 prefix clauses, got %d", len(clauses))
	}
	covered, _ := indexCoversColumns(cat, composite, []catalog.Column{tbl.Columns[0], tbl.Columns[2]})
	p := &Path{Kind: PathIndexScan, Rel: rel, IndexInfo: composite, IndexScanDir: ForwardScanDirection,
		IndexOnly: true, IndexOnlyCovered: covered, IndexClauses: clauses}
	ios, ok := createIndexScanPlan(p).(*IndexOnlyScan)
	if !ok {
		t.Fatalf("want a bare *IndexOnlyScan (no residual Filter), got %T", createIndexScanPlan(p))
	}
	if len(ios.Keys) != 2 || ios.Keys[0] != clauses[0].key || ios.Keys[1] != clauses[1].key || ios.Key != nil {
		t.Fatalf("want Keys = [sk key, flag key] in index order, got Key=%v Keys=%v", ios.Key, ios.Keys)
	}

	// A one-column prefix probe uses Key. The producer declines it here —
	// i_flag is nullable, and the byte-key btree stores no entry with a NULL
	// key column — so the lowering is fed the prefix clauses directly.
	leaf1 := &Filter{Child: &SeqScan{Table: tbl, schema: schema}, Predicate: eqSK, LeafLocal: true}
	rel.baseLeaf = leaf1
	if indexUnboundKeysNotNull(tbl, composite, 1) {
		t.Fatal("a probe leaving nullable i_flag unbound must be declined")
	}
	p.IndexClauses = restrictionEqualityPrefix(cat, tbl, composite, extractFilterConjuncts(leaf1))
	if ios, ok := createIndexScanPlan(p).(*IndexOnlyScan); !ok || ios.Key == nil || ios.Keys != nil {
		t.Fatalf("one-column prefix: want Key set and Keys nil, got %#v", createIndexScanPlan(p))
	}
}

// Slice 2: on the jointree pipeline a single-relation range band over an
// indexed column is planned by the search's restriction producer as a range
// IndexScan — LowKey/HighKey with the ORIGINAL strictness (a mirrored
// `const op col` is flipped to canonical form) — and, on a single-column
// index, with both bounds dropped from the reinstated Filter (PG's qpqual
// excludes quals redundant with the index quals).
//
// M0146-0061: with no column statistics (default range-band selectivity, 500
// of 100k rows on 10000 pages) PG 18.3 elects a Bitmap Heap Scan over the same
// bounds (VACUUMed table, cost 13.42..1649.51). The default settings now give
// that bitmap probe; the IndexScan lowering is checked with bitmap scans off.
func TestRestrictionRangeIndexScanOnJointreePipeline(t *testing.T) {

	c := saopFixture(t)
	item, ok := c.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	// A measured 100k-row table: the default range-band selectivity then
	// makes the index probe cheaper than the seq scan, as PG would find.
	item.Stats = &catalog.TableStats{RowCount: 100000, Pages: 10000, Analyzed: true}
	cases := []struct {
		sql           string
		lowOp, highOp parser.OpCode
		lowVal, hiVal int64
	}{
		{"SELECT i_item_id FROM item WHERE i_item_sk > 2 AND i_item_sk < 5", parser.OpGt, parser.OpLt, 2, 5},
		{"SELECT i_item_id FROM item WHERE 5 >= i_item_sk AND 2 <= i_item_sk", parser.OpGe, parser.OpLe, 2, 5},
		{"SELECT i_item_id FROM item WHERE i_item_sk BETWEEN 2 AND 5", parser.OpGe, parser.OpLe, 2, 5},
	}
	noBitmap := DefaultPlannerSettings()
	noBitmap.EnableBitmapScan = false
	for _, tc := range cases {
		if def, err := Plan(parseOne(t, tc.sql), c); err != nil {
			t.Fatalf("%s: Plan: %v", tc.sql, err)
		} else if bis := findRangeBitmapIndexScan(def); bis == nil {
			t.Fatalf("%s: want PG's range Bitmap Index Scan, got root %T", tc.sql, def)
		} else if lo, ok := bis.LowKey.(*IntegerConst); !ok || lo.Value != tc.lowVal || bis.LowOp != tc.lowOp {
			t.Fatalf("%s: bitmap low bound %v/%v, want %d/%v", tc.sql, bis.LowKey, bis.LowOp, tc.lowVal, tc.lowOp)
		} else if hi, ok := bis.HighKey.(*IntegerConst); !ok || hi.Value != tc.hiVal || bis.HighOp != tc.highOp {
			t.Fatalf("%s: bitmap high bound %v/%v, want %d/%v", tc.sql, bis.HighKey, bis.HighOp, tc.hiVal, tc.highOp)
		}
		node, err := PlanWithSettings(parseOne(t, tc.sql), c, noBitmap)
		if err != nil {
			t.Fatalf("%s: Plan: %v", tc.sql, err)
		}
		scan := findIndexScan(node)
		if scan == nil {
			t.Fatalf("%s: want a range IndexScan, got root %T", tc.sql, node)
		}
		lo, lok := scan.LowKey.(*IntegerConst)
		hi, hok := scan.HighKey.(*IntegerConst)
		if (scan.Index.Name != "item_pkey" && scan.Index.Name != "idx_item_sk_flag") || !lok || !hok || lo.Value != tc.lowVal || hi.Value != tc.hiVal ||
			scan.LowOp != tc.lowOp || scan.HighOp != tc.highOp || scan.Key != nil || len(scan.Keys) != 0 {
			t.Fatalf("%s: got IndexScan %s lo=%v/%v hi=%v/%v", tc.sql, scan.Index.Name, scan.LowKey, scan.LowOp, scan.HighKey, scan.HighOp)
		}
		// Single-column index: both bounds dropped from the Filter. Composite
		// (the two tie on cost here): the bounds stay as a recheck, since an
		// exclusive padded bound can admit trailing-column entries.
		f := findFilterOver(node, scan)
		if len(scan.Index.Columns) == 1 && f != nil {
			t.Fatalf("%s: both bounds are index quals on a single-column index; want no Filter over the scan, got %v", tc.sql, f.Predicate)
		}
		if len(scan.Index.Columns) > 1 && f == nil {
			t.Fatalf("%s: a composite-index range must keep its bounds as a Filter recheck", tc.sql)
		}
	}
}

// findRangeBitmapIndexScan returns the range-bounded BitmapIndexScan under a
// Bitmap Heap Scan reached through Project/Filter/Sort/Limit, or nil.
func findRangeBitmapIndexScan(n Node) *BitmapIndexScan {
	for n != nil {
		switch v := n.(type) {
		case *BitmapHeapScan:
			if bis, ok := v.Outer.(*BitmapIndexScan); ok && (bis.LowKey != nil || bis.HighKey != nil) {
				return bis
			}
			return nil
		case *Filter:
			n = v.Child
		case *Project:
			n = v.Child
		case *Sort:
			n = v.Child
		case *Limit:
			n = v.Child
		default:
			return nil
		}
	}
	return nil
}

// findFilterOver returns the *Filter whose child is scan, or nil.
func findFilterOver(n Node, scan Node) *Filter {
	for n != nil {
		switch v := n.(type) {
		case *Filter:
			if v.Child == scan {
				return v
			}
			n = v.Child
		case *Project:
			n = v.Child
		case *Sort:
			n = v.Child
		case *Limit:
			n = v.Child
		default:
			return nil
		}
	}
	return nil
}

// Slice 4: on the jointree pipeline a leading-column `IN (…)` is planned by
// the restriction producer as a multi-descent IndexScan (SAOPKeys, one per
// element), the IN dropped from the reinstated Filter and any other conjunct
// kept there; the gates trySAOPIndexScan applies (NOT IN, ALL, `!= ANY`, a
// non-column operand) decline, leaving no SAOP probe.
func TestRestrictionSAOPIndexScanOnJointreePipeline(t *testing.T) {

	c := saopFixture(t)
	item, ok := c.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	item.Stats = &catalog.TableStats{RowCount: 100000, Pages: 10000, Analyzed: true}

	node, err := Plan(parseOne(t, "SELECT i_item_id FROM item WHERE i_item_sk IN (2, 3) AND i_flag > 1"), c)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := findIndexScan(node)
	if scan == nil || len(scan.SAOPKeys) != 2 || scan.Key != nil || len(scan.Keys) != 0 || scan.HighKey != nil {
		t.Fatalf("want a 2-descent SAOP IndexScan, got %+v", scan)
	}
	// On the composite (i_item_sk, i_flag) the `i_flag > 1` bound joins the
	// probe — PG's own choice here, `Index Cond: ((i_item_sk = ANY (...)) AND
	// (i_flag > 1))`; on the single-column pkey there is no second column.
	if hasBound := scan.LowKey != nil; hasBound != (scan.Index.Name == "idx_item_sk_flag") {
		t.Fatalf("%s: a second-column bound belongs exactly to the composite index (LowKey=%v)", scan.Index.Name, scan.LowKey)
	}
	f := findFilterOver(node, scan)
	if scan.LowKey != nil {
		// M0148-0001c3a4 (c): on the composite the bound is an exact index
		// qual (each element's descent bounded by indexRangeBounds), so
		// nothing is left to filter — PG prints no Filter either.
		if f != nil {
			t.Fatalf("i_flag > 1 is an exact index qual on %s; want no Filter, got %v", scan.Index.Name, f.Predicate)
		}
		return
	}
	if f == nil {
		t.Fatal("i_flag > 1 is not an index qual; want it kept as a Filter over the scan")
	}
	if _, isIn := f.Predicate.(*InExpr); isIn {
		t.Fatalf("the IN is applied by the descents; want it dropped from the Filter, got %v", f.Predicate)
	}
	if bin, ok := f.Predicate.(*BinaryOp); !ok || bin.Op != parser.OpGt {
		t.Fatalf("want the Filter to be exactly i_flag > 1, got %T", f.Predicate)
	}

	for _, q := range []string{
		"SELECT i_item_id FROM item WHERE i_item_sk NOT IN (2, 3)",
		"SELECT i_item_id FROM item WHERE i_item_sk = ALL (ARRAY[2, 3])",
		"SELECT i_item_id FROM item WHERE i_item_sk != ANY (ARRAY[2, 3])",
		"SELECT i_item_id FROM item WHERE i_item_sk + 1 IN (2, 3)",
	} {
		node, err := Plan(parseOne(t, q), c)
		if err != nil {
			t.Fatalf("%s: Plan: %v", q, err)
		}
		if s := findIndexScan(node); s != nil && len(s.SAOPKeys) > 0 {
			t.Fatalf("%s: must not become a SAOP probe", q)
		}
	}
}

// Slice 2b: behind an equality prefix, range bounds on the NEXT index column
// become IndexScan.RangePrefix + LowKey/HighKey (PG's
// `Index Cond: ((i_item_sk = 2) AND (i_flag > 5))`). Both the prefix equality
// and the bound leave the Filter: the probe bounds through indexRangeBounds,
// whose open end stops at the column's NULL group (M0148-0001c3a2 — the
// bound used to stay as a Filter recheck, from before that NULL stop).
// Planned with bitmap scans off: this pins the index producer, and the
// bitmap producer takes the same bounds since M0148-0001c3a2.
func TestRestrictionPrefixRangeIndexScanOnJointreePipeline(t *testing.T) {

	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "pr"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
		{Name: "b", Type: catalog.Type{Name: "int4"}},
		{Name: "c", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "pr_ab"}, tbl, []string{"a", "b"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	tbl.Stats = &catalog.TableStats{RowCount: 100000, Pages: 10000, Analyzed: true}

	ps := DefaultPlannerSettings()
	ps.EnableBitmapScan = false
	node, err := PlanWithSettings(parseOne(t, "SELECT c FROM pr WHERE a = 7 AND b > 90"), c, ps)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := findIndexScan(node)
	if scan == nil {
		t.Fatal("want an IndexScan on pr_ab")
	}
	if len(scan.RangePrefix) != 1 || scan.LowKey == nil || scan.LowOp != parser.OpGt || scan.HighKey != nil ||
		scan.Key != nil || len(scan.Keys) != 0 {
		t.Fatalf("want RangePrefix=[7] + LowKey > 90, got prefix=%d lo=%v/%v hi=%v key=%v keys=%d",
			len(scan.RangePrefix), scan.LowKey, scan.LowOp, scan.HighKey, scan.Key, len(scan.Keys))
	}
	if f := findFilterOver(node, scan); f != nil {
		t.Fatalf("both quals are exact index quals; want no Filter, got %T", f.Predicate)
	}
}

// matchBitmapIndexQuals binds a GAPLESS leading prefix only: an equality on
// the second column with the first unbound is not an index qual (it used to
// produce a clause list that createBitmapIndexScanPlan panicked on).
func TestMatchBitmapIndexQualsIsGapless(t *testing.T) {
	cat := saopFixture(t)
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "item"})
	if !ok {
		t.Fatal("item missing")
	}
	var composite *catalog.Index
	for _, idx := range cat.IndexesOnTable(tbl) {
		if idx.Name == "idx_item_sk_flag" {
			composite = idx
		}
	}
	eqFlag := &BinaryOp{Op: parser.OpEq, Left: &ColumnRef{Index: 2, Name: "i_flag"}, Right: &IntegerConst{Value: 7}}
	if got, _ := matchBitmapIndexQuals(nil, composite, tbl, []Expr{eqFlag}, &scanIdentity{}); len(got) != 0 {
		t.Fatalf("i_flag = 7 alone binds no prefix of (i_item_sk, i_flag); got %d clauses", len(got))
	}
}

// SAOP + range: `a IN (7, 8) AND b > 90` on (a, b) has SAOPKeys on a and the bound on b
// (PG `Index Cond: ((a = ANY (...)) AND (b > 90))`), in a bitmap scan too, which is the
// cheaper one as in PG.
func TestRestrictionSAOPPlusRangeOnJointreePipeline(t *testing.T) {
	c := prTestCatalog(t, []string{"a", "b"}, true)
	node, err := Plan(parseOne(t, "SELECT c FROM pr WHERE a IN (7, 8) AND b > 90"), c)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var heap *BitmapHeapScan
	for n := node; n != nil && heap == nil; {
		heap, _ = n.(*BitmapHeapScan)
		kids, _ := planChildNodes(n)
		if n = nil; len(kids) > 0 {
			n = kids[0]
		}
	}
	if heap == nil {
		t.Fatalf("want a BitmapHeapScan, got %T", node)
	}
	scan, ok := heap.Outer.(*BitmapIndexScan)
	if !ok || len(scan.SAOPKeys) != 2 || scan.LowKey == nil || scan.LowOp != parser.OpGt || scan.HighKey != nil {
		t.Fatalf("want SAOPKeys=[7 8] + LowKey > 90, got %+v", heap.Outer)
	}
	if heap.Cond != nil {
		t.Fatalf("both quals are index quals; want no Filter, got %v", heap.Cond)
	}
}

// The byte-key btree stores no entry with a NULL key column, so a probe that
// leaves a NULLABLE key column unbound would miss rows: on (a, b, c) with c
// nullable, `a = 7 AND b > 90` must not use the index; with c NOT NULL it may.
func TestRestrictionProbeDeclinesUnboundNullableKeyColumn(t *testing.T) {

	for _, cNotNull := range []bool{false, true} {
		c := prTestCatalog(t, []string{"a", "b", "c"}, cNotNull)
		// The bitmap producer applies the same NULL-key rule
		// (indexUnboundKeysNotNull); with c nullable it must decline too.
		if node, err := Plan(parseOne(t, "SELECT c FROM pr WHERE a = 7 AND b > 90"), c); err != nil {
			t.Fatalf("Plan: %v", err)
		} else if !cNotNull && planHasBitmapIndexScan(node) {
			t.Fatal("c nullable: a bitmap probe binding (a, b) would miss (7, 95, NULL)")
		}
		ps := DefaultPlannerSettings()
		ps.EnableBitmapScan = false
		node, err := PlanWithSettings(parseOne(t, "SELECT c FROM pr WHERE a = 7 AND b > 90"), c, ps)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		// The index has all columns that the statement reads.
		only := 0
		forEachPlanNode(node, func(n Node) bool {
			if x, ok := n.(*IndexOnlyScan); ok && len(x.Keys) == 1 && x.LowKey != nil {
				only++
			}
			return true
		})
		if (only == 1) != cNotNull {
			t.Fatalf("c NOT NULL is %v, and there are %d index-only scans with prefix and range", cNotNull, only)
		}
		node, err = PlanWithSettings(parseOne(t, "SELECT c FROM pr WHERE a = 7 AND b > 90"), withScanToggles(c, false, true, true), ps)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		scan := findIndexScan(node)
		if !cNotNull && scan != nil {
			t.Fatalf("c nullable: an index probe binding (a, b) would miss (7, 95, NULL); got IndexScan %s", scan.Index.Name)
		}
		if cNotNull && (scan == nil || len(scan.RangePrefix) != 1) {
			t.Fatalf("c NOT NULL: want the prefix+range probe, got %+v", scan)
		}
	}
}

// prTestCatalog builds pr(a, b, c int4) — c NOT NULL when cNotNull — with one
// btree index on idxCols and measured 100k-row statistics.
func prTestCatalog(t *testing.T, idxCols []string, cNotNull bool) *catalog.InMemory {
	t.Helper()
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "pr"}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
		{Name: "b", Type: catalog.Type{Name: "int4"}},
		{Name: "c", Type: catalog.Type{Name: "int4"}, NotNull: cNotNull},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "pr_idx"}, tbl, idxCols, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	tbl.Stats = &catalog.TableStats{RowCount: 100000, Pages: 10000, Analyzed: true}
	return c
}

// planHasBitmapIndexScan reports whether a Bitmap Index Scan sits under n
// (through the wrappers findFilterOver walks, and a bitmap heap scan).
func planHasBitmapIndexScan(n Node) bool {
	for n != nil {
		switch v := n.(type) {
		case *BitmapIndexScan:
			return true
		case *BitmapHeapScan:
			n = v.Outer
		case *BitmapAnd, *BitmapOr:
			return true
		case *Filter:
			n = v.Child
		case *Project:
			n = v.Child
		case *Sort:
			n = v.Child
		case *Limit:
			n = v.Child
		default:
			return false
		}
	}
	return false
}
