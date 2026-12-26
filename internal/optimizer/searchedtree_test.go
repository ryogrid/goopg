package optimizer

// M0127-P5.5-f-ii-a — the searched-subtree tag (searchedtree.go).
//
// The tag is LIVE in production since M0127-P5.9 (2026-08-06):
// `GOOPG_PGSHAPED_DP` defaults ON, so real trees carry it and these tests are
// no longer its only observer. Two of them are unusual and
// deserve the note: `TestLegacyPosMapAlreadyStoppedAtTheBoundaryProject` and
// `TestElidedSearchRootIsTheHoleTheTagCloses` assert on what the code did
// BEFORE this task, because the value of the tag is exactly the difference
// between those two shapes — and a later loop that "simplifies" the tag away
// needs to be able to see which half was already covered and which was not.

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// stNamedEqui is `equiClauseOn` with NAMED operands.
//
// The P5.5-e fixtures build their clause operands with `col(i)`, which leaves
// `ColumnRef.Name` empty, so a check of names would pass vacuously. That is a fair model of nothing: the search's real clauses come
// from the resolved WHERE predicate (`joinrestrict.go`), whose ColumnRefs carry
// the column name. So these tests supply names, and the vacuity is recorded
// rather than inherited.
func stNamedEqui(left, right RelSet, leftCol, rightCol int, leftName, rightName string) *restrictInfo {
	ri := equiClause(left, right)
	ri.leftKey = &ColumnRef{Index: leftCol, Name: leftName, Type: catalog.Type{Name: "int4"}}
	ri.rightKey = &ColumnRef{Index: rightCol, Name: rightName, Type: catalog.Type{Name: "int4"}}
	return ri
}

// stHashRoot is `cprHashRoot` with a named clause: `a.a0 = b.b1`, written in
// binding coordinates as col(0) = col(3).
func stHashRoot(outer, inner *RelOptInfo) *Path {
	key := stNamedEqui(relsetOf(0), relsetOf(1), 0, 3, "a0", "b1")
	return cpjHashPath(cpjLeafPath(outer), cpjLeafPath(inner), []*restrictInfo{key}, nil)
}

// stBindings builds the FROM-clause bindings for createplanjoin_test.go's
// two-rel fixture: `a` at binding columns 0-1, `b` at 2-4.
func stBindings(a, b *RelOptInfo) []rangeBinding {
	return []rangeBinding{
		{table: a.baseLeaf.(*SeqScan).Table, alias: a.baseLeaf.(*SeqScan).Alias, offset: 0},
		{table: b.baseLeaf.(*SeqScan).Table, alias: b.baseLeaf.(*SeqScan).Alias, offset: 2},
	}
}

// stTargetIndices renders a Project's pass-through targets as the child columns
// they read, which is the boundary map in its stored form.
func stTargetIndices(t *testing.T, p *Project) []int {
	t.Helper()
	out := make([]int, len(p.Targets))
	for i, tg := range p.Targets {
		cr, ok := tg.(*ColumnRef)
		if !ok {
			t.Fatalf("boundary target %d = %T, want a pass-through *ColumnRef", i, tg)
		}
		out[i] = cr.Index
	}
	return out
}

// TestSearchRootCarriesTheTagInBothShapes: the tag must be a property of the
// SEARCH, not of whether a boundary Project happened to be needed. A caller
// that reordered gets a tagged `*Project`; a caller whose order already was
// binding order gets a tagged `*Join`. If only the first were tagged, the
// elided case — the common left-deep one — would be the unprotected one.
func TestSearchRootCarriesTheTagInBothShapes(t *testing.T) {
	a, b := cpjTwoRel()

	reordered := createPlanAtSearchRoot(stHashRoot(b, a), 5)
	if _, ok := reordered.(*Project); !ok {
		t.Fatalf("reordering root = %T, want the boundary *Project", reordered)
	}
	if !isSearchedTree(reordered) {
		t.Errorf("the boundary *Project is not tagged as a searched subtree")
	}

	a2, b2 := cpjTwoRel()
	elided := createPlanAtSearchRoot(stHashRoot(a2, b2), 5)
	if _, ok := elided.(*Join); !ok {
		t.Fatalf("elided root = %T, want the *Join unchanged", elided)
	}
	if !isSearchedTree(elided) {
		t.Errorf("the elided search root is not tagged; the legacy posmap family would walk into it")
	}

	// A tree nobody searched answers false, and so does a node kind that
	// cannot carry the tag at all.
	if isSearchedTree(&SeqScan{schema: cpjSchema("a", 2)}) {
		t.Errorf("an untouched scan reports itself as a searched subtree")
	}
	if isSearchedTree(&Limit{}) {
		t.Errorf("a node kind with no tag field reports true")
	}
}

// TestMarkSearchedTreeRefusesAnUntaggableRoot pins the loud failure. A future
// `createPlan` arm that returns a root kind nobody embedded `searchedTree` in
// would otherwise produce a SILENTLY untagged subtree — which is a plan that
// runs and returns wrong rows, the exact class this milestone removes.
func TestMarkSearchedTreeRefusesAnUntaggableRoot(t *testing.T) {
	defer func() {
		r := recover()
		msg, _ := r.(string)
		if !strings.Contains(msg, "cannot carry the searched-subtree tag") {
			t.Fatalf("panic %q does not name the untaggable root kind", r)
		}
	}()
	markSearchedTree(&Limit{})
}

// Four tests lived here until C-20b (take3 08 §9.2, 2026-09-07), and all four
// were pins on the searched subtree's OPACITY to the legacy bindings-posmap
// family: `TestLegacyPosMapAlreadyStoppedAtTheBoundaryProject`,
// `TestElidedSearchRootIsTheHoleTheTagCloses`,
// `TestBuildBindingsPosMapAdvancesPastASearchedTree` and
// `TestApplyJoinTreePosMapDoesNotDescendIntoASearchedTree`.
//
// They went with `buildBindingsPosMap` / `applyJoinTreePosMap` themselves —
// deleted on a census showing the family moved zero ColumnRefs over TPC-H and
// TPC-DS on both `GOOPG_PGSHAPED_DP` arms, with byte-identical plans without
// it (joinlayout.go carries the numbers). An opacity pin outlives neither the
// pass it is opaque to nor the map it declines to build.
//
// The tag itself is NOT deleted with them, and neither is the rest of this
// file: `isSearchedTree` has eight surviving consumers (narrowoutput.go,
// pushdown.go, createplanroot.go, nl_index_join.go, enclosingtree.go,
// scan_input_rewrite.go).

// TestSearchedJoinInputRelOfDescendsOnlyThroughPassThroughs pins the R54
// restricted accessor's contract: it finds the search rel through the
// measured Sort(Project(Join)) wrapper family and every other
// row-preserving pass-through, and returns nil at anything that can change
// the row count between the search rel and the aggregate — where a wrong
// scope's rows would silently seed the outer aggregate. The stop list is the
// point: each entry is a shape `searchedRelOf` would walk through via
// `boundaryWalkChildren` and this accessor must not.
func TestSearchedJoinInputRelOfDescendsOnlyThroughPassThroughs(t *testing.T) {
	rel := fetchUpperRel(newUpperRels(), UpperGroupAgg, 0, 0)
	rel.Rows = 1834
	marked := func() Node {
		s := &SeqScan{schema: cpjSchema("a", 2)}
		markSearchedTree(s)
		s.setSearchRel(rel)
		return s
	}

	passThroughs := map[string]func(Node) Node{
		"bare":               func(n Node) Node { return n },
		"Project":            func(n Node) Node { return &Project{Child: n} },
		"Sort(Project)":      func(n Node) Node { return &Sort{Child: &Project{Child: n}} },
		"Gather":             func(n Node) Node { return &Gather{Child: n} },
		"GatherMerge":        func(n Node) Node { return &GatherMerge{Child: n} },
		"OrdinalityWrap":     func(n Node) Node { return &OrdinalityWrap{Child: n} },
		"LockRows":           func(n Node) Node { return &LockRows{Child: n} },
		"Memoize(IndexScan)": func(n Node) Node { return n },
	}
	// Memoize carries a typed *IndexScan child, so it needs its own marked
	// root rather than the shared SeqScan one.
	midx := &IndexScan{}
	markSearchedTree(midx)
	midx.setSearchRel(rel)
	passThroughs["Memoize(IndexScan)"] = func(n Node) Node { return &Memoize{Child: midx} }

	for name, wrap := range passThroughs {
		if got := searchedJoinInputRelOf(wrap(marked())); got != rel {
			t.Errorf("%s: got rel %v, want the searched rel", name, got)
		}
	}

	cappedLimit, cappedOffset := &ColumnRef{}, &ColumnRef{}
	deep := marked()
	for i := 0; i < 40; i++ {
		deep = &Project{Child: deep}
	}
	stops := map[string]Node{
		"nil":               nil,
		"unmarked":          &SeqScan{schema: cpjSchema("a", 2)},
		"marked-nil-rel":    mustMarkWithoutRel(t),
		"Aggregate":         &Aggregate{Child: marked()},
		"WindowAgg":         &WindowAgg{Child: marked()},
		"Distinct":          &Distinct{Child: marked()},
		"DistinctOn":        &DistinctOn{Child: marked()},
		"Filter":            &Filter{Child: marked()},
		"Limit":             &Limit{Child: marked()},
		"SetOp":             &SetOp{Left: marked(), Right: marked()},
		"Join":              &Join{Left: marked(), Right: marked()},
		"LockRows-capped":   &LockRows{Child: marked(), LimitCount: cappedLimit},
		"LockRows-offset":   &LockRows{Child: marked(), OffsetCount: cappedOffset},
		"Memoize-nil-child": &Memoize{},
		"40-deep":           deep,
	}
	for name, n := range stops {
		if got := searchedJoinInputRelOf(n); got != nil {
			t.Errorf("%s: got rel rows=%v, want nil (descent must stop here)", name, got.Rows)
		}
	}
}

// mustMarkWithoutRel marks a carrier without stamping a rel: the accessor
// returns the rel, not the tag, so a marked root with nothing stamped reads
// as absent (fail-closed) rather than panicking.
func mustMarkWithoutRel(t *testing.T) Node {
	t.Helper()
	s := &SeqScan{schema: cpjSchema("a", 2)}
	return markSearchedTree(s)
}

// TestSearchedCheapestTotalInputRebuildsADisplacedInput is the M0146-0005u
// mechanism pin: when the seam's fraction pick committed the searched root
// to a path that is NOT the rel's cheapest-total, the helper rebuilds the
// boundary node over the cheapest-total path so upper stages can price it
// (`input_rel->cheapest_total_path`, planner.c:7122). The rel's Pathlist
// is fabricated into that state by repointing CheapestTotal at a sibling
// path whose total is made cheaper — the same situation `finalPath`
// produces under a LIMIT, without needing a statistical fixture.
func TestSearchedCheapestTotalInputRebuildsADisplacedInput(t *testing.T) {
	a, b := cpjTwoRel()
	committed := stHashRoot(a, b)
	committed.Cost = Cost{Startup: 1, Total: 100}
	node := createPlanAtSearchRoot(committed, 5)
	rel := searchedRelOf(node)
	if rel == nil {
		t.Fatal("searched root carries no rel — the fixture must stamp one")
	}

	// A merge path over the same rels, reordered (b outer): lowers to the
	// same five binding coordinates through a boundary *Project, strictly
	// cheaper than the committed subtree.
	key := stNamedEqui(a.Relids, b.Relids, 0, 3, "a0", "b1")
	other := cpjMergePath(cpjLeafPath(b), cpjLeafPath(a), []*restrictInfo{key}, nil, nil)
	other.Cost = Cost{Startup: 0.5, Total: 50}

	// No displacement yet: no cheapest-total path at all, then the
	// committed path itself — both must decline, or the arms above would
	// file every candidate over an identical input twice.
	rel.CheapestTotal = nil
	if got, p := searchedCheapestTotalInput(node); got != nil || p != nil {
		t.Fatalf("nil cheapest-total: got (%v, %v), want (nil, nil)", got, p)
	}
	rel.CheapestTotal = committed
	if got, p := searchedCheapestTotalInput(node); got != nil || p != nil {
		t.Fatalf("undisplaced input: got (%v, %v), want (nil, nil)", got, p)
	}

	// A path that cannot reproduce the boundary row — a leaf path covers
	// two of the five coordinates — must decline rather than land on
	// boundaryMap's hole panic.
	rel.CheapestTotal = &Path{Kind: PathSeqScan, Rel: a, Rows: a.Rows, Cost: Cost{Total: 1}}
	if got, p := searchedCheapestTotalInput(node); got != nil || p != nil {
		t.Fatalf("short-emission path: got (%v, %v), want (nil, nil)", got, p)
	}

	// Displace: the fraction pick's situation — a strictly cheaper
	// cheapest-total path the committed subtree displaced.
	rel.CheapestTotal = other
	got, p := searchedCheapestTotalInput(node)
	if got == nil || p != other {
		t.Fatalf("displaced input: got (%v, %v), want (rebuilt node, %v)", got, p, other)
	}
	sr, ok := got.(searchRootNode)
	if !ok || !sr.isFromJoinSearch() || sr.searchedRel() != other.Rel {
		t.Fatalf("rebuilt root lost the searched-tree tag/rel (%T)", got)
	}
	if !outputSchemaEqual(got.Output(), node.Output()) {
		t.Fatalf("rebuilt input emits a different row: got %v, want %v", got.Output(), node.Output())
	}
	if got == node {
		t.Fatal("rebuild returned the committed subtree, not the path's own")
	}
	// The reordered path reaches the boundary through a *Project — the
	// merge root itself sits below it.
	proj, isProj := got.(*Project)
	if !isProj {
		t.Fatalf("reordered rebuild = %T, want the boundary *Project", got)
	}
	if _, isJoin := proj.Child.(*Join); !isJoin {
		t.Fatalf("boundary child = %T, want the merge *Join", proj.Child)
	}

	// A Sort-wrapped searched input splices the same rebuild underneath.
	wrapped := &Sort{Child: node}
	got2, p2 := searchedCheapestTotalInput(wrapped)
	if got2 == nil || p2 != other {
		t.Fatalf("Sort-wrapped displaced input: got (%v, %v), want (spliced node, %v)", got2, p2, other)
	}
	srt, isSort := got2.(*Sort)
	if !isSort {
		t.Fatalf("splice dropped the wrapper: got %T, want *Sort", got2)
	}
	if _, isProj := srt.Child.(*Project); !isProj {
		t.Fatalf("spliced searched root = %T, want the boundary *Project", srt.Child)
	}
}

// TestSearchedClassesOf: what the search knows of its columns by position holds for
// the output of a node only as far as the columns are still at their places. The
// columns 0 and 2 of the searched tree are equal.
func TestSearchedClassesOf(t *testing.T) {
	schema := Schema{{Name: "k", SourceTableIdx: 1}, {Name: "s", SourceTableIdx: 1}, {Name: "k", SourceTableIdx: 2}}
	col := func(i int) *ColumnRef {
		return &ColumnRef{Index: i, Name: schema[i].Name, SourceTableIdx: schema[i].SourceTableIdx}
	}
	rel := &RelOptInfo{}
	rel.usefulKeys = &pathkeyUsefulness{classMembers: []classMember{{expr: col(0), id: 1}, {expr: col(2), id: 1}}}
	marked := func() Node {
		s := &SeqScan{schema: schema}
		markSearchedTree(s)
		s.setSearchRel(rel)
		return s
	}
	project := func(at ...int) *Project {
		p := &Project{Child: marked()}
		for _, i := range at {
			p.Targets = append(p.Targets, col(i))
			p.schema = append(p.schema, schema[i])
		}
		return p
	}
	computed := project(0, 1, 2)
	computed.Targets[2] = &IntegerConst{Value: 1}
	computed.schema = Schema{schema[0], schema[1], {Name: "k"}}
	for name, c := range map[string]struct {
		node Node
		want bool
	}{
		"the tree itself":   {marked(), true},
		"Filter(Limit)":     {&Filter{Child: &Limit{Child: marked()}}, true},
		"Sort(GatherMerge)": {&Sort{Child: &GatherMerge{Child: marked()}}, true},
		"WindowAgg":         {&WindowAgg{Child: marked()}, true},
		"Project in order":  {project(0, 1, 2), true},
		"one column more":   {project(0, 1, 2, 1), true},
		"other partner":     {project(0, 2, 1), false},
		"exchanged":         {project(2, 1, 0), false},
		"computed partner":  {computed, false},
		"Aggregate":         {&Aggregate{Child: marked()}, false},
		"Filter(Aggregate)": {&Filter{Child: &Aggregate{Child: marked()}}, false},
		"Distinct":          {&Distinct{Child: marked()}, false},
		"SubqueryScan":      {&SubqueryScan{Child: &Aggregate{Child: marked()}}, false},
		"unmarked":          {&SeqScan{schema: schema}, false},
	} {
		if got := searchedClassesOf(c.node, rel).equivalentWithin(col(0), &ColumnRef{Index: 2}); got != c.want {
			t.Errorf("%s: the columns 0 and 2 are equal: %v, want %v", name, got, c.want)
		}
	}
}
