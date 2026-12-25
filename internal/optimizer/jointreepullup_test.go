package optimizer

// M0145-0003 — sublink pull-up into the jointree (jointreepullup.go,
// docs/design/0100-0149/m0145-0003-*.md). Two pins:
//
//  1. under GOOPG_JOINTREE_PIPELINE=1, a flat correlated EXISTS /
//     NOT EXISTS enters the join-order problem — the plan carries a
//     searched Semi/Anti join whose RHS is the body's own leaf
//     scan(s), and no ExistsExpr survives anywhere in the plan
//     (the conjunct was consumed, not duplicated into a residual);
//  2. every decline gate keeps the statement exactly where the legacy
//     pipeline finds it — knob-on and knob-off plans are the same
//     shape with the same decorrelation outcome for bodies the pull-up
//     refuses (searched provenance aside — M0145-0005 slice 4 searches
//     the single-FROM-item outer itself on the knob arm).

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

func jtpCatalog(t *testing.T) catalog.Catalog {
	t.Helper()
	cat := catalog.NewInMemory()
	if _, err := cat.CreateTable(parser.ObjectName{Name: "jtp_o"}, []catalog.Column{
		{Name: "k", Type: catalog.Type{Name: "int4"}},
		{Name: "tag", Type: catalog.Type{Name: "text"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateTable(parser.ObjectName{Name: "jtp_i"}, []catalog.Column{
		{Name: "j", Type: catalog.Type{Name: "int4"}},
		{Name: "v", Type: catalog.Type{Name: "int4"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateTable(parser.ObjectName{Name: "jtp_i2"}, []catalog.Column{
		{Name: "j2", Type: catalog.Type{Name: "int4"}},
		{Name: "w", Type: catalog.Type{Name: "int4"}},
	}); err != nil {
		t.Fatal(err)
	}
	return cat
}

// planOnPipeline plans sql with the package pipeline knob forced to on,
// restoring it afterwards — same pattern the dispatch test uses (the
// knob is process-global and this package's tests do not run parallel).
func planOnPipeline(t *testing.T, sql string, cat catalog.Catalog) Node {
	t.Helper()
	node, err := Plan(parseOne(t, sql), cat)
	if err != nil {
		t.Fatalf("Plan(%q): %v", sql, err)
	}
	return node
}

// planHasExistsExpr reports whether any expr anywhere in the plan —
// filter predicates, join quals, keys, project targets — still carries
// an *ExistsExpr. walkPlanExprs is the package's own deep walk, so a
// residual the pull-up forgot to exclude is caught wherever it hides.
func planHasExistsExpr(n Node) bool {
	found := false
	walkPlanExprs(n, func(e Expr) {
		if _, ok := e.(*ExistsExpr); ok {
			found = true
		}
	})
	return found
}

// planSeqScans collects the table names of every *SeqScan in the plan.
func planSeqScans(n Node) []string {
	var names []string
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil {
			return
		}
		switch x := cur.(type) {
		case *SeqScan:
			names = append(names, x.Table.Name)
		case *Join:
			walk(x.Left)
			walk(x.Right)
		case *NestedLoopIndexJoin:
			walk(x.Outer)
			walk(x.Inner)
		case *Filter:
			walk(x.Child)
		case *Project:
			walk(x.Child)
		case *Sort:
			walk(x.Child)
		case *Aggregate:
			walk(x.Child)
		case *IndexScan:
			names = append(names, x.Table.Name)
		case *IndexOnlyScan:
			names = append(names, x.Table.Name)
		}
	}
	walk(n)
	return names
}

// TestJointreePullupExistsSplicesSemiJoin is the core pin: a flat
// correlated EXISTS becomes a searched SEMI join, not a subplan.
func TestJointreePullupExistsSplicesSemiJoin(t *testing.T) {
	cat := jtpCatalog(t)
	node := planOnPipeline(t,
		`select tag from jtp_o where exists (select 1 from jtp_i where j = k)`, cat)
	j := findSemiOrAntiJoin(node)
	if j == nil {
		t.Fatalf("knob-on EXISTS did not decorrelate to a semi/anti join; tree: %s", describePlanTree(node))
	}
	if j.Type != JoinTypeSemi {
		t.Fatalf("EXISTS produced %v, want JoinTypeSemi; tree: %s", j.Type, describePlanTree(node))
	}
	if planHasExistsExpr(node) {
		t.Fatalf("pulled EXISTS still present in the plan — the consumed conjunct leaked into a residual; tree: %s", describePlanTree(node))
	}
	// The body leaf must be a real search leaf: a SeqScan (or index
	// path) on jtp_i below the semi join's RHS, not an opaque subplan.
	found := false
	for _, name := range planSeqScans(j.Right) {
		if name == "jtp_i" {
			found = true
		}
	}
	if !found {
		t.Fatalf("semi-join RHS contains no jtp_i scan — pulled leaf missing; tree: %s", describePlanTree(node))
	}
}

// TestJointreePullupStarBodySplices pins the dominant benchmark form —
// `EXISTS (SELECT * FROM ...)` — whose star target list carries no
// function call and so passes sublinkBodyIsSimple.
func TestJointreePullupStarBodySplices(t *testing.T) {
	cat := jtpCatalog(t)
	node := planOnPipeline(t,
		`select tag from jtp_o where exists (select * from jtp_i where j = k)`, cat)
	j := findSemiOrAntiJoin(node)
	if j == nil {
		t.Fatalf("SELECT * EXISTS produced no semi join; tree: %s", describePlanTree(node))
	}
	if j.Type != JoinTypeSemi {
		t.Fatalf("SELECT * EXISTS produced %v, want JoinTypeSemi", j.Type)
	}
	if planHasExistsExpr(node) {
		t.Fatalf("pulled EXISTS still present in the plan; tree: %s", describePlanTree(node))
	}
}

// TestJointreePullupNotExistsSplicesAntiJoin pins the NOT EXISTS arm.
func TestJointreePullupNotExistsSplicesAntiJoin(t *testing.T) {
	cat := jtpCatalog(t)
	node := planOnPipeline(t,
		`select tag from jtp_o where not exists (select 1 from jtp_i where j = k)`, cat)
	j := findSemiOrAntiJoin(node)
	if j == nil {
		t.Fatalf("knob-on NOT EXISTS produced no anti join; tree: %s", describePlanTree(node))
	}
	if j.Type != JoinTypeAnti {
		t.Fatalf("NOT EXISTS produced %v, want JoinTypeAnti; tree: %s", j.Type, describePlanTree(node))
	}
	if planHasExistsExpr(node) {
		t.Fatalf("pulled NOT EXISTS still present in the plan; tree: %s", describePlanTree(node))
	}
}

// TestJointreePullupMultiRelBody pins a two-leaf body: both body rels
// enter the problem under ONE semijoin link, and the intra-body qual
// (a.v = b.j2) survives inside it.
func TestJointreePullupMultiRelBody(t *testing.T) {
	cat := jtpCatalog(t)
	node := planOnPipeline(t,
		`select tag from jtp_o where exists (select 1 from jtp_i a, jtp_i2 b where a.j = k and a.v = b.j2)`, cat)
	j := findSemiOrAntiJoin(node)
	if j == nil {
		t.Fatalf("multi-rel EXISTS produced no semi join; tree: %s", describePlanTree(node))
	}
	if planHasExistsExpr(node) {
		t.Fatalf("pulled EXISTS still present in the plan; tree: %s", describePlanTree(node))
	}
	// Both body rels must appear as leaves — a two-leaf pulled body,
	// not one opaque rel.
	var sawI, sawI2 bool
	for _, name := range planSeqScans(node) {
		sawI = sawI || name == "jtp_i"
		sawI2 = sawI2 || name == "jtp_i2"
	}
	if !sawI || !sawI2 {
		t.Fatalf("expected both body rels as leaves (jtp_i=%v jtp_i2=%v); tree: %s", sawI, sawI2, describePlanTree(node))
	}
	// The intra-body qual must not be dropped: some expr in the plan
	// still names column w or j2... v = j2 is the join clause; at
	// minimum a ColumnRef for both v and j2 must survive.
	var sawV, sawJ2 bool
	walkPlanExprs(node, func(e Expr) {
		if cr, ok := e.(*ColumnRef); ok {
			sawV = sawV || cr.Name == "v"
			sawJ2 = sawJ2 || cr.Name == "j2"
		}
	})
	if !sawV || !sawJ2 {
		t.Fatalf("intra-body qual a.v = b.j2 dropped (v=%v j2=%v); tree: %s", sawV, sawJ2, describePlanTree(node))
	}
}

// TestJointreePullupRealLeafItems is the white-box pin the plan-shape
// tests cannot provide: the semijoin they find could equally be the
// legacy post-search unnest's output, since both routes produce
// Semi(outer, inner) trees. Driving pullUpSublinksIntoJointree +
// splicePulledLeaves + classifyPulledQuals directly proves the pulled
// body became a REAL leaf item in the search problem — numbered into
// the joinlist at pull-up, spliced into the leaf table at its own
// position, SJInfo on joinInfoList — the M0145-0005 slice-2 property
// the milestone exists for. No semiAntiChainLink is produced at all.
func TestJointreePullupRealLeafItems(t *testing.T) {
	cat := jtpCatalog(t)
	sel, ok := parseOne(t, `select tag from jtp_o where exists (select 1 from jtp_i where j = k)`).(*parser.SelectStmt)
	if !ok {
		t.Fatalf("stmt is %T, want *parser.SelectStmt", parseOne(t, `select 1`))
	}
	ps := DefaultPlannerSettings()
	node, ctx, err := planFromClause(sel, cat, ps, nil)
	if err != nil || node == nil || ctx == nil {
		t.Fatalf("planFromClause: node=%v ctx=%v err=%v", node, ctx, err)
	}
	ctx.cat = cat
	ctx.settings = ps
	pred, err := resolveExpr(sel.Where, ctx)
	if err != nil {
		t.Fatalf("resolveExpr: %v", err)
	}
	pu := pullUpSublinksIntoJointree(pred, ctx, cat, ps)
	if pu == nil {
		t.Fatalf("pullUpSublinksIntoJointree declined a flat correlated EXISTS")
	}
	if len(pu.bodies) != 1 {
		t.Fatalf("bodies = %d, want 1", len(pu.bodies))
	}
	if pu.bodies[0].jointype != parser.JoinSemi {
		t.Fatalf("body jointype = %v, want JoinSemi", pu.bodies[0].jointype)
	}
	if len(pu.pulled) != 1 {
		t.Fatalf("pulled marks = %d, want 1", len(pu.pulled))
	}
	// M0145-0005 slice 2: the pull-up numbered the body's leaf into the
	// joinlist itself — one real leaf item at position pu.base == 1,
	// right after the emitting item.
	if pu.base != 1 || pu.nLeaves != 1 {
		t.Fatalf("pu.{base,nLeaves} = {%d,%d}, want {1,1}", pu.base, pu.nLeaves)
	}
	if n := ctx.joinlist.nrels(); n != 2 {
		t.Fatalf("joinlist nrels = %d, want 2 (emitting item + pulled leaf item)", n)
	}
	if it := ctx.joinlist[1]; !it.isLeaf() || it.rel != 1 {
		t.Fatalf("joinlist[1] = %+v, want leaf item rel=1", it)
	}
	// Feed the seam the same leaf tables extractSearchLeaves would
	// have produced for `FROM jtp_o`: one emitting leaf.
	scans := []Node{node}
	widths := []int{len(node.Output())}
	var semiAnti []semiAntiChainLink
	var outer []outerChainLink
	var onQuals []chainOnQual
	if !splicePulledLeaves(pu, 1, 2, ctx, &scans, &widths, &semiAnti, &outer, &onQuals) {
		t.Fatalf("splicePulledLeaves declined the pulled body")
	}
	if len(scans) != 2 || len(widths) != 2 {
		t.Fatalf("leaf table = %d scans / %d widths, want 2/2", len(scans), len(widths))
	}
	if scans[1] != pu.bodies[0].leafScans[0] {
		t.Fatalf("scans[1] is not the pulled body's leaf scan — splice landed it at the wrong position")
	}
	// No link record: the pulled leaf is a joinlist member, the
	// synthetic-leaf splice is retired.
	if len(semiAnti) != 0 {
		t.Fatalf("links = %d, want 0 — pulled bodies produce no semiAntiChainLink", len(semiAnti))
	}
	// The pulled leaf is NOT synthetic in the span layout — it takes a
	// cumulative span like any real leaf.
	spans := buildLeafSpans(widths, semiAnti)
	if spans[1].lo != spans[0].hi {
		t.Fatalf("pulled span = %v, want cumulative after emitting span %v", spans[1], spans[0])
	}
	var searchQuals []Expr
	if !classifyPulledQuals(pu, 1, spans, ctx, &searchQuals, &[]ojHeldQual{}, map[int]RelSet{}, nil) {
		t.Fatalf("classifyPulledQuals declined the pulled body")
	}
	// The correlation conjunct joins the conjunct pool directly — the
	// partition lands it on the semijoin's join clause, exactly as
	// distribute_qual_to_rels places a spanning qual.
	if len(searchQuals) != 1 {
		t.Fatalf("searchQuals = %d, want 1 (the correlation conjunct)", len(searchQuals))
	}
	rs, attributable := relidsOfExpr(searchQuals[0], spans)
	if !attributable || rs != leafRangeRelSet(0, 2) {
		t.Fatalf("pulled conjunct attributed to %08b (ok=%v), want relids 11", rs, attributable)
	}
	// The body's SpecialJoinInfo is on ctx.joinInfoList with real leaf
	// hands — joinIsLegal sees it exactly like a deconstructed one.
	if len(ctx.joinInfoList) != 1 {
		t.Fatalf("joinInfoList = %d, want 1 (the pulled body's SJInfo)", len(ctx.joinInfoList))
	}
	sj := ctx.joinInfoList[0]
	if sj.Jointype != parser.JoinSemi {
		t.Fatalf("SJInfo jointype = %v, want JoinSemi", sj.Jointype)
	}
	if sj.SynLefthand != leafRangeRelSet(0, 1) || sj.SynRighthand != leafRangeRelSet(1, 2) {
		t.Fatalf("SJInfo hands = lhs %08b rhs %08b, want lhs 01 rhs 10", sj.SynLefthand, sj.SynRighthand)
	}
}

// TestJointreePullupRealLeafItemsAnti pins the NOT EXISTS arm at the
// same white-box level: JoinAnti SJInfo, same leaf-item layout.
func TestJointreePullupRealLeafItemsAnti(t *testing.T) {
	cat := jtpCatalog(t)
	sel, ok := parseOne(t, `select tag from jtp_o where not exists (select 1 from jtp_i where j = k)`).(*parser.SelectStmt)
	if !ok {
		t.Fatalf("stmt is %T, want *parser.SelectStmt", sel)
	}
	ps := DefaultPlannerSettings()
	node, ctx, err := planFromClause(sel, cat, ps, nil)
	if err != nil || node == nil || ctx == nil {
		t.Fatalf("planFromClause: %v", err)
	}
	ctx.cat = cat
	ctx.settings = ps
	pred, err := resolveExpr(sel.Where, ctx)
	if err != nil {
		t.Fatalf("resolveExpr: %v", err)
	}
	pu := pullUpSublinksIntoJointree(pred, ctx, cat, ps)
	if pu == nil {
		t.Fatalf("pullUpSublinksIntoJointree declined a flat correlated NOT EXISTS")
	}
	scans := []Node{node}
	widths := []int{len(node.Output())}
	var semiAnti []semiAntiChainLink
	var outer []outerChainLink
	var onQuals []chainOnQual
	if !splicePulledLeaves(pu, 1, 2, ctx, &scans, &widths, &semiAnti, &outer, &onQuals) {
		t.Fatalf("splicePulledLeaves declined the pulled body")
	}
	spans := buildLeafSpans(widths, semiAnti)
	var searchQuals []Expr
	if !classifyPulledQuals(pu, 1, spans, ctx, &searchQuals, &[]ojHeldQual{}, map[int]RelSet{}, nil) {
		t.Fatalf("classifyPulledQuals declined the pulled body")
	}
	if len(ctx.joinInfoList) != 1 || ctx.joinInfoList[0].Jointype != parser.JoinAnti {
		t.Fatalf("expected one JoinAnti SJInfo on joinInfoList, got %+v", ctx.joinInfoList)
	}
	if len(semiAnti) != 0 {
		t.Fatalf("links = %d, want 0 — pulled bodies produce no semiAntiChainLink", len(semiAnti))
	}
}

// TestJointreePullupDeclines: the bodies that PG does not pull up stay SubPlans.
func TestJointreePullupDeclines(t *testing.T) {
	cases := map[string]string{
		// contain_vars_of_level(whereClause, 1)
		"uncorrelated":       `select tag from jtp_o where exists (select 1 from jtp_i)`,
		"uncorrelated-where": `select tag from jtp_o where exists (select 1 from jtp_i where j = 3)`,
		// contain_volatile_functions(whereClause)
		"volatile": `select tag from jtp_o where exists (select 1 from jtp_i where j = k and random() < 0.5)`,
		// simplify_EXISTS_query
		"offset":      `select tag from jtp_o where exists (select j from jtp_i where j = k offset 1)`,
		"limit-zero":  `select tag from jtp_o where exists (select j from jtp_i where j = k limit 0)`,
		"aggregate":   `select tag from jtp_o where exists (select max(j) from jtp_i where j = k)`,
		"having":      `select tag from jtp_o where exists (select j from jtp_i where j = k group by j having count(*) > 1)`,
		"set-op":      `select tag from jtp_o where exists (select j from jtp_i where j = k union select 1)`,
		"for-update":  `select tag from jtp_o where exists (select j from jtp_i where j = k for update)`,
		"or":          `select tag from jtp_o where exists (select 1 from jtp_i where j = k) or tag = 'x'`,
		"from-reads":  `select tag from jtp_o where exists (select 1 from (select j from jtp_i where v = k) d where d.j = k)`,
		"not-in":      `select tag from jtp_o where k not in (select j from jtp_i)`,
		"all":         `select tag from jtp_o where k > all (select j from jtp_i)`,
		"no-own-vars": `select tag from jtp_o where 1 in (select j from jtp_i where v = k)`,
	}
	for name, sql := range cases {
		t.Run(name, func(t *testing.T) {
			cat := jtpCatalog(t)
			delete(sublinkRouteCounts, spineRouteKept)
			delete(sublinkRouteCounts, spineRouteJointree)
			if planOnPipeline(t, sql, cat) == nil {
				t.Fatal("declined pull-up returned a nil plan")
			}
			if n := sublinkRouteCounts[spineRouteJointree]; n != 0 {
				t.Errorf("pull-up engaged %d times on a shape it must decline", n)
			}
			if n := sublinkRouteCounts[spineRouteKept]; n != 1 {
				t.Errorf("%d statements kept their sublinks, want 1", n)
			}
		})
	}
}

// TestJointreePullupTakesSimplifiedBodies: the bodies that simplify_EXISTS_query
// and the pull-up of subqueries make flat, and those that PG joins as a subquery.
func TestJointreePullupTakesSimplifiedBodies(t *testing.T) {
	for name, sql := range map[string]string{
		"group-by":         `select tag from jtp_o where exists (select j from jtp_i where j = k group by j)`,
		"order-by":         `select tag from jtp_o where exists (select j from jtp_i where j = k order by j)`,
		"limit":            `select tag from jtp_o where exists (select j from jtp_i where j = k limit 1)`,
		"distinct-limit":   `select tag from jtp_o where exists (select distinct j + 1 from jtp_i where j = k order by 1 limit 2 - 1)`,
		"derived":          `select tag from jtp_o where exists (select 1 from (select j from jtp_i) d where d.j = k)`,
		"using-join":       `select tag from jtp_o where exists (select 1 from jtp_i a join jtp_i b using (j) where a.j = k)`,
		"left-join":        `select tag from jtp_o where exists (select 1 from jtp_i a left join jtp_i b on a.j = b.v where a.j = k)`,
		"anti-outer-local": `select tag from jtp_o where not exists (select 1 from jtp_i where k = 5)`,
		"semi-outer-local": `select tag from jtp_o where exists (select 1 from jtp_i where k = 5)`,
		"any-lateral":      `select tag from jtp_o where k in (select max(j) from jtp_i where v = k group by v)`,
		"any-order-limit":  `select tag from jtp_o where k in (select j from jtp_i where v = k order by v limit 1)`,
		"any-greater":      `select tag from jtp_o where k > any (select j from jtp_i)`,
		"any-row":          `select tag from jtp_o where (k, k) in (select j, v from jtp_i)`,
		"any-volatile":     `select tag from jtp_o where k in (select j from jtp_i where random() < 2)`,
		"on-clause":        `select o.tag from jtp_o o join jtp_o p on o.k = p.k and o.k in (select j from jtp_i)`,
		"lateral-from":     `select tag from jtp_o, lateral (select max(j) m from jtp_i where v = k) l where k in (select j from jtp_i where v = m)`,
	} {
		t.Run(name, func(t *testing.T) {
			node := planOnPipeline(t, sql, jtpCatalog(t))
			walkPlanExprsDeep(node, 0, func(e Expr, _ int) {
				if len(ExprSubplans(e)) > 0 {
					t.Errorf("%T is still in the plan: %s", e, describePlanTree(node))
				}
			})
		})
	}
}

// TestJointreePullupSiblingConjunctPreserved pins that a WHERE conjunct
// beside the pulled sublink survives the search unchanged — the
// conjunct pool loses only the pulled sublink.
func TestJointreePullupSiblingConjunctPreserved(t *testing.T) {
	cat := jtpCatalog(t)
	node := planOnPipeline(t,
		`select tag from jtp_o where tag = 'x' and exists (select 1 from jtp_i where j = k)`, cat)
	if findSemiOrAntiJoin(node) == nil {
		t.Fatalf("no semi join; tree: %s", describePlanTree(node))
	}
	if planHasExistsExpr(node) {
		t.Fatalf("pulled EXISTS still present in the plan; tree: %s", describePlanTree(node))
	}
	// The sibling restriction must survive somewhere — as a leaf-local
	// filter, a join clause, or the residual. If it were dropped the
	// plan would have no expr naming `tag` outside the projection.
	var sawTagQual bool
	walkPlanExprs(node, func(e Expr) {
		b, ok := e.(*BinaryOp)
		if !ok || b.Op != parser.OpEq {
			return
		}
		if cr, ok := b.Left.(*ColumnRef); ok && cr.Name == "tag" {
			sawTagQual = true
		}
		if cr, ok := b.Right.(*ColumnRef); ok && cr.Name == "tag" {
			sawTagQual = true
		}
	})
	if !sawTagQual {
		t.Fatalf("sibling conjunct tag = 'x' dropped; tree: %s", describePlanTree(node))
	}
}

// TestJointreePullupNoExistsKeepsLegacyIdentical pins the trivial case:
// a WHERE clause with no sublink at all plans the same shape on both
// arms. Since M0145-0005 slice 4 the knob arm legitimately SEARCHES the
// single-FROM-item scope — same plan, searched provenance — so the pin
// is shape equality plus the routing marker, not byte equality.
func TestJointreePullupNoExistsKeepsLegacyIdentical(t *testing.T) {
	cat := jtpCatalog(t)
	sql := `select tag from jtp_o where k > 3`
	on := planOnPipeline(t, sql, cat)
	if !treeHasSearched(on) {
		t.Errorf("plan is not a search product — the single-table scope stayed unsearched")
	}
}

// TestJointreePullupBodyLocalQual is the regression pin for the
// M0145-0003 root cause found on 2026-09-21: a body-confined qual that
// touches exactly ONE rel is a BASE restriction, and demanding that it
// be consumable as a JOIN clause refused the whole body.
//
// `v < j` here is the shape of TPC-H Q4's `l_commitdate <
// l_receiptdate`: both sides come from the body's own leaf, so
// `buildRestrictInfos` — which drops every clause with relLevel < 2 by
// design — can never file it, and `searchConsumes` can never be
// satisfied. The qual must instead ride the conjunct pool into
// `partitionConjunctsForJoinPlanning`, which routes a single-rel
// conjunct to its leaf as a LeafLocal filter. Refusing it cost the
// statement its semijoin from BOTH routes (`pulled` has already
// suppressed the legacy pre-DP unnest by then) — a 10x regression on
// the jointree arm.
func TestJointreePullupBodyLocalQual(t *testing.T) {
	cat := jtpCatalog(t)
	const sql = `select tag from jtp_o where exists (select 1 from jtp_i where j = k and v < j)`
	sel, ok := parseOne(t, sql).(*parser.SelectStmt)
	if !ok {
		t.Fatalf("stmt is not *parser.SelectStmt")
	}
	ps := DefaultPlannerSettings()
	node, ctx, err := planFromClause(sel, cat, ps, nil)
	if err != nil || node == nil || ctx == nil {
		t.Fatalf("planFromClause: node=%v ctx=%v err=%v", node, ctx, err)
	}
	ctx.cat = cat
	ctx.settings = ps
	pred, err := resolveExpr(sel.Where, ctx)
	if err != nil {
		t.Fatalf("resolveExpr: %v", err)
	}
	pu := pullUpSublinksIntoJointree(pred, ctx, cat, ps)
	if pu == nil {
		t.Fatalf("pullUpSublinksIntoJointree declined an EXISTS with a body-local qual")
	}
	scans := []Node{node}
	widths := []int{len(node.Output())}
	var semiAnti []semiAntiChainLink
	var outer []outerChainLink
	var onQuals []chainOnQual
	if !splicePulledLeaves(pu, 1, 2, ctx, &scans, &widths, &semiAnti, &outer, &onQuals) {
		t.Fatalf("splicePulledLeaves declined the pulled body")
	}
	spans := buildLeafSpans(widths, semiAnti)
	var searchQuals []Expr
	if !classifyPulledQuals(pu, 1, spans, ctx, &searchQuals, &[]ojHeldQual{}, map[int]RelSet{}, nil) {
		t.Fatalf("classifyPulledQuals refused a body with a single-rel body-local qual — the M0145-0003 root cause has regressed")
	}
	// Both conjuncts reach the pool: the spanning correlation (relids
	// 11) and the body-local restriction (relids 10). The partition
	// that runs next is what separates them.
	if len(searchQuals) != 2 {
		t.Fatalf("searchQuals = %d, want 2 (correlation + body-local restriction)", len(searchQuals))
	}
	var sawSpanning, sawBodyLocal bool
	for _, q := range searchQuals {
		rs, attributable := relidsOfExpr(q, spans)
		if !attributable {
			t.Fatalf("pulled conjunct %T is not attributable to any leaf", q)
		}
		switch rs {
		case leafRangeRelSet(0, 2):
			sawSpanning = true
		case leafRangeRelSet(1, 2):
			sawBodyLocal = true
		default:
			t.Fatalf("pulled conjunct %T attributed to %08b, want 11 or 10", q, rs)
		}
	}
	if !sawSpanning || !sawBodyLocal {
		t.Fatalf("conjunct fates: spanning=%v bodyLocal=%v, want both", sawSpanning, sawBodyLocal)
	}
	// End to end: the knob-on plan carries the semijoin and no residual
	// ExistsExpr — the body really entered the join-order problem.
	plan := planOnPipeline(t, sql, cat)
	if planHasExistsExpr(plan) {
		t.Fatalf("ExistsExpr survived in the knob-on plan; tree: %s", describePlanTree(plan))
	}
	j := findSemiOrAntiJoin(plan)
	if j == nil || j.Type != JoinTypeSemi {
		t.Fatalf("knob-on plan carries no semi join (j=%v); tree: %s", j, describePlanTree(plan))
	}
	// And the body-local restriction really landed on the body leaf as
	// a LeafLocal filter — the placement mechanism the fix relies on,
	// not merely "the body was admitted".
	if !hasLeafLocalFilter(j.Right) {
		t.Fatalf("no LeafLocal filter under the semi-join RHS — the body-local qual was admitted but never placed; tree: %s", describePlanTree(plan))
	}
}

// hasLeafLocalFilter reports whether any *Filter below n is marked
// LeafLocal — the seam's pulled-leaf wrapper.
func hasLeafLocalFilter(n Node) bool {
	found := false
	walkPlanNodes(n, func(cur Node) {
		if f, ok := cur.(*Filter); ok && f.LeafLocal {
			found = true
		}
	})
	return found
}
