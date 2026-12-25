package optimizer

import (
	"math"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// B-14 (P2-09a) — ScalarArrayOp index path fixtures.
//
// Moved shapes: a bare `indexed_col IN (consts)` / `indexed_col = ANY (...)`
// probes the index (IndexScan.SAOPKeys, one descent per element).
// Unmoved shapes: anything outside `match_saopclause_to_indexcol`'s gates
// (indxpath.c:3136 — useOr-only, left indexkey, const array, opfamily)
// stays on SeqScan. These are unit (planner-shape) proofs, not bench runs:
// the Q45 gate shape (10-element PK probe with `= ANY` cond) is covered by
// TestSAOPQ45ShapeMoves, and the must-not-move Q12/Q19/Q22/Q8 family
// (expression operands, unindexed columns) by the unmoved pins.

// findIndexScan returns the first *IndexScan under n (through the wrapper
// nodes planContainsIndexScan sees through, plus Join/NLI children for the
// multi-table rewrite pin), or nil.
func findIndexScan(n Node) *IndexScan {
	if n == nil {
		return nil
	}
	switch v := n.(type) {
	case *IndexScan:
		return v
	case *Project:
		return findIndexScan(v.Child)
	case *Filter:
		return findIndexScan(v.Child)
	case *Sort:
		return findIndexScan(v.Child)
	case *Limit:
		return findIndexScan(v.Child)
	case *Join:
		if s := findIndexScan(v.Left); s != nil {
			return s
		}
		return findIndexScan(v.Right)
	case *NestedLoopIndexJoin:
		if s := findIndexScan(v.Outer); s != nil {
			return s
		}
		if v.Inner != nil {
			return findIndexScan(v.Inner)
		}
	}
	return nil
}

// saopFixture builds the B-14 fixture catalog: an `item`-like table with a
// single-column btree PK on id, a varchar btree index on name, and an
// unindexed flag column — plus a second table for the multi-table
// (rewrite-pass) shape.
func saopFixture(t *testing.T) catalog.Catalog {
	t.Helper()
	c := catalog.NewInMemory()
	item, err := c.CreateTable(parser.ObjectName{Name: "item"}, []catalog.Column{
		{Name: "i_item_sk", Type: catalog.Type{Name: "int4"}, NotNull: true},
		{Name: "i_item_id", Type: catalog.Type{Name: "varchar"}, NotNull: false},
		{Name: "i_flag", Type: catalog.Type{Name: "int4"}, NotNull: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "item_pkey"},
		item, []string{"i_item_sk"}, true, "btree", false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "idx_item_id"},
		item, []string{"i_item_id"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	// Composite index leading with i_item_sk: the SAOP probe binds its
	// leading column (prefix descent, M0053-0001 rule). Registered AFTER
	// item_pkey so the single-column index stays preferred.
	if _, err := c.CreateIndex(parser.ObjectName{Name: "idx_item_sk_flag"},
		item, []string{"i_item_sk", "i_flag"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	store, err := c.CreateTable(parser.ObjectName{Name: "store"}, []catalog.Column{
		{Name: "s_sk", Type: catalog.Type{Name: "int4"}, NotNull: true},
		{Name: "s_name", Type: catalog.Type{Name: "varchar"}, NotNull: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "store_pkey"},
		store, []string{"s_sk"}, true, "btree", false); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSAOPMovedShapes(t *testing.T) {
	c := saopFixture(t)
	cases := []struct {
		name  string
		sql   string
		wantN int
	}{
		{"int PK IN", "SELECT i_item_id FROM item WHERE i_item_sk IN (2, 3, 5)", 3},
		{"varchar IN", "SELECT i_item_sk FROM item WHERE i_item_id IN ('A', 'B')", 2},
		{"any array spelling", "SELECT i_item_id FROM item WHERE i_item_sk = ANY (ARRAY[2, 3])", 2},
		// PG's transformAExprIn turns a one-element IN list into `=`:
		// `Index Cond: (i_item_sk = 7)` (PG 18.3), so the probe is a plain
		// equality key, not a ScalarArrayOp (wantN 0 = expect Key).
		{"single element", "SELECT i_item_id FROM item WHERE i_item_sk IN (7)", 0},
		{"null element kept", "SELECT i_item_id FROM item WHERE i_item_sk IN (7, NULL)", 2},
		{"duplicate elements kept", "SELECT i_item_id FROM item WHERE i_item_sk IN (7, 7, 8)", 3},
		// The only key is the array itself; the executor takes it apart.
		{"array parameter", "SELECT i_item_id FROM item WHERE i_item_sk = ANY ($1::integer[])", 1},
		{"text array parameter on varchar", "SELECT i_item_sk FROM item WHERE i_item_id = ANY ($1::text[])", 1},
		{"text array literal on varchar", `SELECT i_item_sk FROM item WHERE i_item_id = ANY ('{A,"B 1"}'::text[])`, 2},
		{"parameter elements", "SELECT i_item_id FROM item WHERE i_item_sk IN ($1, $2)", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node, err := planIndexSubject(parseOne(t, tc.sql), c)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			scan := findIndexScan(node)
			if scan == nil {
				t.Fatalf("%s: want IndexScan, got plan without one", tc.sql)
			}
			if tc.wantN == 0 {
				if scan.Key == nil || len(scan.SAOPKeys) != 0 {
					t.Fatalf("%s: want a plain equality Key (PG's `=`), got Key=%v SAOPKeys=%d", tc.sql, scan.Key, len(scan.SAOPKeys))
				}
				return
			}
			if len(scan.SAOPKeys) != tc.wantN {
				t.Fatalf("%s: SAOPKeys has %d elements, want %d", tc.sql, len(scan.SAOPKeys), tc.wantN)
			}
			if scan.Key != nil || len(scan.Keys) > 0 || scan.LowKey != nil || scan.HighKey != nil {
				t.Fatalf("%s: SAOP probe must not set Key/Keys/LowKey/HighKey", tc.sql)
			}
		})
	}
}

// TestSAOPQ45ShapeMoves is the falsifiable gate's unit proof: the TPC-DS Q45
// SubPlan-1 shape (`i_item_sk IN (2, 3, 5, 7, 11, 13, 17, 19, 23, 29)` over
// the item PK — bench/tpcds/plans-pg/Q45.txt:28 renders
// `Index Cond: (i_item_sk = ANY (...))`) must move Seq→Index.
func TestSAOPQ45ShapeMoves(t *testing.T) {
	c := saopFixture(t)
	node, err := planIndexSubject(parseOne(t,
		"SELECT i_item_id FROM item WHERE i_item_sk IN (2, 3, 5, 7, 11, 13, 17, 19, 23, 29)"), c)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := findIndexScan(node)
	if scan == nil {
		t.Fatalf("Q45 shape: want IndexScan, got plan without one")
	}
	if scan.Index == nil || scan.Index.Name != "item_pkey" {
		t.Fatalf("Q45 shape: want probe on item_pkey, got %v", scan.Index)
	}
	if len(scan.SAOPKeys) != 10 {
		t.Fatalf("Q45 shape: SAOPKeys has %d elements, want 10", len(scan.SAOPKeys))
	}
}

// TestSAOPWithConjunctMoves pins the multi-conjunct single-table shape:
// the IN probes (SAOPKeys) while the remaining range conjunct stays as the
// Filter — the same division the `=` rewrite arm performs.
func TestSAOPWithConjunctMoves(t *testing.T) {
	c := saopFixture(t)
	// PG always has a block count for the relation: 0 here, so
	// estimate_rel_size applies its 10-page floor and a density row count
	// (plancat.c), under which PG 18.3 elects the Index Scan on
	// idx_item_sk_flag. Without a sizer the catalog reports no size at all
	// and the seq path is priced as one row on one page, a state PG never
	// plans against (M0145-0008 flip; M0145-0029 slice 5 records the oracle).
	c.(*catalog.InMemory).SetRelationSizer(func(storage.RelFileNode) (int64, bool) { return 0, true })
	// Bitmap scans off: this pins the INDEX producer's SAOP shape. Since
	// M0148-0001c3a2 the bitmap producer takes `IN` too, as PG's does, and
	// PG's own margin here is one hundredth (Index Scan 8.17 against Bitmap
	// Heap Scan 8.18 on PG 18.3, both on idx_item_sk_flag; a goopg server in
	// the same never-analyzed 10-page state also elects the 8.17 Index
	// Scan). This catalog-only fixture prices the index path at 12.32 on
	// item_pkey without the i_flag bound, so the bitmap would win
	// (ledgered, M0148-0001c3a2).
	ps := DefaultPlannerSettings()
	ps.EnableBitmapScan = false
	node, err := PlanWithSettings(parseOne(t,
		"SELECT i_item_id FROM item WHERE i_item_sk IN (2, 3) AND i_flag > 1"), c, ps)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := findIndexScan(node)
	if scan == nil {
		t.Fatalf("IN plus conjunct: want IndexScan, got plan without one")
	}
	if len(scan.SAOPKeys) != 2 {
		t.Fatalf("IN plus conjunct: SAOPKeys has %d elements, want 2", len(scan.SAOPKeys))
	}
}

func TestSAOPUnmovedShapes(t *testing.T) {
	c := saopFixture(t)
	cases := []struct {
		name string
		sql  string
	}{
		// useOr-only gate (ALL semantics are not a union of descents).
		{"NOT IN", "SELECT i_item_id FROM item WHERE i_item_sk NOT IN (2, 3)"},
		{"not-equal ANY", "SELECT i_item_id FROM item WHERE i_item_sk != ANY (ARRAY[2, 3])"},
		{"ALL", "SELECT i_item_id FROM item WHERE i_item_sk = ALL (ARRAY[2, 3])"},
		{"range ANY", "SELECT i_item_id FROM item WHERE i_item_sk > ANY (ARRAY[2, 3])"},
		// Left-indexkey gate (expression operands have no probe column).
		{"substr IN", "SELECT i_item_id FROM item WHERE substr(i_item_id, 1, 5) IN ('A', 'B')"},
		{"additive IN", "SELECT i_item_id FROM item WHERE i_item_sk + 1 IN (2, 3)"},
		// Const-array gate.
		{"IN subquery", "SELECT i_item_id FROM item WHERE i_item_sk IN (SELECT s_sk FROM store)"},
		// `= ANY (i_flag)` is not an unmoved shape: PG 18.3 rejects the
		// scalar operand at parse-analysis with 42809 (parse_oper.c
		// make_scalar_array_op), pinned by TestAnyAllScalarOperandRejected
		// (M0122-0015f). The column-ELEMENT case that stays legal in PG is
		// the ARRAY[i_flag] form below.
		{"array of column", "SELECT i_item_id FROM item WHERE i_item_sk = ANY (ARRAY[i_flag])"},
		{"mixed const/col", "SELECT i_item_id FROM item WHERE i_item_sk IN (2, i_flag)"},
		// Unindexed column (the TPC-H Q12 bench shape: no index, no probe).
		{"unindexed col", "SELECT i_item_id FROM item WHERE i_flag IN (2, 3)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node, err := Plan(parseOne(t, tc.sql), c)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if planContainsIndexScan(node) {
				t.Fatalf("%s: must stay on SeqScan, got plan with IndexScan", tc.sql)
			}
		})
	}
}

// TestAnyAllScalarOperandRejected pins M0122-0015f: PG's
// make_scalar_array_op (parse_oper.c) demands an array right operand for
// `x op ANY (...)` / `x op ALL (...)` — measured byte-for-byte against the
// PG 18.3 oracle, which answers `SELECT 1 = ANY (1);` with SQLSTATE 42809
// "op ANY/ALL (array) requires array on right side". The positive controls
// are the forms the oracle ACCEPTS and goopg must keep planning: the
// direct ARRAY[...] splice, a parenthesised ARRAY (array_construct),
// ARRAY over a column, the `'{1}'` literal (PG coerces UNKNOWN to the
// array type; its evaluation path is ledgered), a subquery, and the plain
// IN spelling with a column element.
func TestAnyAllScalarOperandRejected(t *testing.T) {
	c := saopFixture(t)
	t.Run("reject", func(t *testing.T) {
		for _, sql := range []string{
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (i_flag)",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (2)",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (i_flag + 1)",
			"SELECT i_item_id FROM item WHERE i_item_sk > ALL (i_flag)",
			"SELECT i_item_id FROM item WHERE i_item_sk != ANY (2)",
			"SELECT i_item_sk = ANY (true) FROM item",
		} {
			_, err := Plan(parseOne(t, sql), c)
			pe, ok := err.(*PlanError)
			if !ok {
				t.Errorf("%s: want *PlanError, got %v", sql, err)
				continue
			}
			if pe.Code != "42809" || pe.Message != "op ANY/ALL (array) requires array on right side" {
				t.Errorf("%s: got %s %q, want 42809 make_scalar_array_op message", sql, pe.Code, pe.Message)
			}
		}
	})
	t.Run("accept", func(t *testing.T) {
		for _, sql := range []string{
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (ARRAY[2, 3])",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY ((ARRAY[2]))",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (ARRAY[i_flag])",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY ('{1}')",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (SELECT s_sk FROM store)",
			"SELECT i_item_id FROM item WHERE i_item_sk IN (2, i_flag)",
			"SELECT i_item_id FROM item WHERE i_item_sk = ANY (ARRAY[2]::int4[])",
		} {
			if _, err := Plan(parseOne(t, sql), c); err != nil {
				t.Errorf("%s: want plan, got %v", sql, err)
			}
		}
	})
}

// TestSAOPNumSAScansCost pins the B-14 cost slice in btreeIndexAMCost
// (selfuncs.c:7086-7103, :7718-7719, :7762-7782): the descent charge scales
// with the clamped scan count on the total side only, and the descents'
// index pages go through genericcostestimate's Mackert-Lohman arm. The
// inputs leave loopCount unset — an unparameterised path, cost_index's
// loop_count 1 — which is exactly where the descents used to be multiplied
// by zero and priced as one page (M0146-0172).
func TestSAOPNumSAScansCost(t *testing.T) {
	cp := defaultCostParams()
	base := indexScanInputs{
		relPages: 100, relTuples: 10000,
		indexPages: 90, indexTuples: 10000, treeHeight: 2,
		selectivity: 0.01, correlation: 0, totalTablePages: 200,
	}
	// ceil(log2(10000)) = 14 comparisons plus (height+1) pages at 50 each.
	descent := (14 + float64(base.treeHeight+1)*pageCPUMultiplier) * cp.cpuOperatorCost
	// One index page touched per descent (rint(100/n) tuples is under one
	// page of this 90-page index): the single scan pays one random page,
	// n descents pay Mackert-Lohman over n touches.
	mlPages := func(touches float64) float64 {
		return indexPagesFetched(touches, int64(base.indexPages), base.indexPages, base.totalTablePages, cp.effectiveCacheSize) * cp.randomPageCost
	}
	onePage := cp.randomPageCost

	single := costIndexScan(cp, base)
	if single.Startup != descent {
		t.Fatalf("single-descent startup = %v, want descent %v", single.Startup, descent)
	}

	// Unset (0) and 1 both mean a single descent: identical costs.
	for _, n := range []float64{0, 1} {
		in := base
		in.numSAScans = n
		got := costIndexScan(cp, in)
		if got != single {
			t.Fatalf("numSAScans=%v cost = %+v, want single-descent %+v", n, got, single)
		}
	}

	// 10 descents: startup unchanged (first descent), total up by 9 more
	// descents and by the pages ten descents touch instead of one.
	in := base
	in.numSAScans = 10
	multi := costIndexScan(cp, in)
	if multi.Startup != single.Startup {
		t.Fatalf("SAOP startup = %v, want single-descent startup %v", multi.Startup, single.Startup)
	}
	if want := single.Total + 9*descent - onePage + mlPages(10); math.Abs(multi.Total-want) > 1e-9 {
		t.Fatalf("SAOP total = %v, want single total + 9 descents + ML(10) pages - 1 page = %v", multi.Total, want)
	}
	if !(multi.Total > single.Total+9*descent) {
		t.Fatalf("SAOP total = %v: ten descents must touch more than the single scan's one page", multi.Total)
	}

	// Clamp: 100000 descents on a 90-page index clamp to ceil(90/3) = 30.
	// The per-descent tuple count is rint(100/30) = 3, so the tuple-CPU
	// charge prices 90 tuples over the 30 descents, not the full 100
	// (selfuncs.c:7150 — the same division SAOP descents go through).
	in.numSAScans = 100000
	clamped := costIndexScan(cp, in)
	if want := single.Total + 29*descent - 10*cp.cpuIndexTupleCost - onePage + mlPages(30); math.Abs(clamped.Total-want) > 1e-9 {
		t.Fatalf("clamped total = %v, want single total + 29 descents - 10 tuples + ML(30) pages - 1 page = %v", clamped.Total, want)
	}

	// The shared index side feeds the bitmap cost too: the same descent
	// scaling applies there (rule #2 — sibling paths price together).
	bmBase, _ := costBitmapIndexScan(cp, base, 1)
	in.numSAScans = 10
	bmMulti, _ := costBitmapIndexScan(cp, in, 1)
	if want := bmBase.Total + 9*descent - onePage + mlPages(10); math.Abs(bmMulti.Total-want) > 1e-9 {
		t.Fatalf("bitmap SAOP total = %v, want bitmap base + 9 descents + ML(10) pages - 1 page = %v", bmMulti.Total, want)
	}
}

// TestSAOPArrayParameter: an array of unknown contents counts as ten elements of
// unknown value (scalararraysel, estimate_array_length), and an array of another
// type than the column's is no key.
func TestSAOPArrayParameter(t *testing.T) {
	for e, want := range map[Expr]bool{
		&ParamRef{Number: 1, Type: catalog.Type{Name: "int4", IsArray: true}}: true,
		&ParamRef{Number: 1}: true, // takes the column's type
		&ParamRef{Number: 1, Type: catalog.Type{Name: "int8", IsArray: true}}: false,
		&ParamRef{Number: 1, Type: catalog.Type{Name: "int4"}}:                false,
		&CastExpr{Operand: &ParamRef{Number: 1}, TargetType: "integer[]"}:     true,
		&CastExpr{Operand: &ParamRef{Number: 1}, TargetType: "text[]"}:        false,
		&CastExpr{Operand: &IntegerConst{Value: 1}, TargetType: "integer[]"}:  false,
	} {
		keys, ok := saopArrayKey(catalog.Column{Type: catalog.Type{Name: "int4"}}, e)
		if ok != want || ok && !SAOPArrayKey(keys) {
			t.Errorf("%#v: key %v, want %v", e, ok, want)
		}
	}
	if n := saopDescents(indexPathClause{saop: []Expr{&ParamRef{Number: 1, Type: catalog.Type{Name: "int4", IsArray: true}}}}); n != 10 {
		t.Errorf("%v descents, want 10", n)
	}
	in := &InExpr{Operand: &ColumnRef{}, Quantified: true, List: []Expr{&ParamRef{Number: 1}}}
	s1 := inListElementSelectivity(in, &ColumnRef{}, &ParamRef{}, nil, 0, nil)
	if got, want := runtimeArraySelectivity(in, &ColumnRef{}, nil), 1-math.Pow(1-s1, 10); math.Abs(got-want) > 1e-12 {
		t.Errorf("selectivity %v, want %v", got, want)
	}
}
