package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TidScan reads the rows of a table at given places: `ctid = value` and
// `ctid = ANY (array)` (nodeTidscan.c).
type TidScan struct {
	PlanCost
	InitPlanCharge
	searchedTree

	pos   int
	Table *catalog.Table
	Alias string
	RTID  int32
	// LockParentOID is as in SeqScan.
	LockParentOID uint32
	// TidQuals are the conditions that give the places, of which one has to
	// hold: TidScan.tidquals.
	TidQuals []Expr
	// CurrentOf is a cursor: the scan reads the row that it is on. TidQuals is
	// empty then.
	CurrentOf string
	schema    Schema
	// PrivilegeCheckRole and PrivilegeCheckRoleSet are as in SeqScan.
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
}

func (n *TidScan) Pos() int       { return n.pos }
func (n *TidScan) Output() Schema { return n.schema }

// TidQual is the condition of the scan as one expression.
func (n *TidScan) TidQual() Expr {
	if len(n.TidQuals) > parser.LongChain {
		return balancedChain(parser.OpOr, n.TidQuals)
	}
	qual := n.TidQuals[0]
	for _, q := range n.TidQuals[1:] {
		qual = &BinaryOp{pos: q.Pos(), Op: parser.OpOr, Left: qual, Right: q}
	}
	return qual
}

// TidQualValues are the expressions that a TID qual compares ctid with. If array
// is set it is one, whose value is an array.
func TidQualValues(qual Expr) (values []Expr, array bool) {
	switch q := qual.(type) {
	case *BinaryOp:
		if _, isCtid := q.Left.(*CTIDExpr); isCtid {
			return []Expr{q.Right}, false
		}
		return []Expr{q.Left}, false
	case *InExpr:
		return q.List, isArrayOperand(q)
	}
	return nil, false
}

// isArrayOperand reports `x op ANY (array)`, as opposed to a list of elements.
func isArrayOperand(e *InExpr) bool {
	return e.Quantified && !e.SplicedArray && len(e.List) == 1
}

// addTidScanPaths is create_tidscan_paths without the paths for join clauses and
// for ranges. CURRENT OF needs none, as nothing else can read its row: see
// currentRowScans.
func (s *searchCtx) addTidScanPaths(cat catalog.Catalog) {
	for i, rel := range s.levelRels(1) {
		if i < len(s.relInfos) && s.relInfos[i].table != nil {
			s.addTidScanPath(rel, cat)
		}
	}
}

func (s *searchCtx) addTidScanPath(rel *RelOptInfo, cat catalog.Catalog) {
	id, _, ok := scanLeafFor(rel.baseLeaf)
	if !ok || !s.cp.enableTidScan || id.table.ForeignServerName != "" || id.table.View != nil {
		return
	}
	conjuncts := extractFilterConjuncts(rel.baseLeaf)
	quals := tidQualsOf(conjuncts, cat)
	if len(quals) == 0 {
		return
	}
	addPath(rel, &Path{
		Kind:         PathTidScan,
		Rel:          rel,
		Rows:         rel.Rows,
		Cost:         costTidScan(s.cp, quals, conjuncts),
		ParallelSafe: rel.ParallelSafeForPath(),
		tidQuals:     quals,
	}, "scan.tid")
	setCheapest(rel)
}

// tidQualsOf is TidQualFromRestrictInfoList: the conditions on ctid, one of which
// every row has to meet; nil if there are none.
func tidQualsOf(conjuncts []Expr, cat catalog.Catalog) []Expr {
	var single Expr
	var either []Expr
	for _, c := range conjuncts {
		if or, ok := c.(*BinaryOp); ok && or.Op == parser.OpOr {
			var quals []Expr
			for _, arm := range flattenExprOr(c) {
				found := tidQualsOf(flattenExprAnd(arm), cat)
				if found == nil {
					quals = nil
					break
				}
				quals = append(quals, found...)
			}
			if quals != nil && (either == nil || len(quals) < len(either)) {
				either = quals
			}
		} else if single == nil && isTidQual(c, cat) {
			single = c
		}
	}
	if single != nil {
		return []Expr{single}
	}
	return either
}

// isTidQual is RestrictInfoIsTidQual: ctid compared with what does not depend on
// the row.
func isTidQual(e Expr, cat catalog.Catalog) bool {
	switch q := e.(type) {
	case *BinaryOp:
		_, left := q.Left.(*CTIDExpr)
		_, right := q.Right.(*CTIDExpr)
		if q.Op != parser.OpEq || left == right {
			return false
		}
	case *InExpr:
		if _, isCtid := q.Operand.(*CTIDExpr); !isCtid || q.Plan != nil || q.Subquery != nil || q.Negated ||
			q.NotEqualAny || q.AllOp || q.AnyOp != 0 && q.AnyOp != parser.OpEq || len(q.List) == 0 {
			return false
		}
	default:
		return false
	}
	values, array := TidQualValues(e)
	for _, v := range values {
		if !isTidValue(v, array) || readsRow(v) || exprListHasVolatileBuiltin([]Expr{v}, cat) {
			return false
		}
	}
	return true
}

// isTidValue reports an expression of type tid, or tid[], or one of unknown type
// that becomes it.
func isTidValue(e Expr, array bool) bool {
	switch e.(type) {
	case *StringConst, *NullConst:
		return true
	}
	t := exprType(e)
	if _, isParam := e.(*ParamRef); isParam && (t.Name == "" || t.Name == "unknown") {
		return true
	}
	name, isArray := t.Name, t.IsArray
	if elem, ok := strings.CutSuffix(name, "[]"); ok {
		name, isArray = elem, true
	}
	return name == "tid" && isArray == array
}

// readsRow reports an expression that depends on the row scanned.
func readsRow(e Expr) bool {
	reads := false
	known := walkExprRefs(e, scopeSignal, exprVisitor{Visit: func(x Expr) bool {
		switch x.(type) {
		case *ColumnRef, *CTIDExpr, *TableOidExpr, *MergeWholeRowRef, *MergeActionExpr:
			reads = true
		case *SubqueryExpr, *ArraySubqueryExpr, *ExistsExpr, *InExpr:
			reads = reads || !SublinkIsInitPlan(x)
		}
		return !reads
	}})
	return reads || !known
}

// costTidScan is cost_tidscan.
func costTidScan(cp costParams, quals, conjuncts []Expr) Cost {
	tuples := 0.0
	for _, q := range quals {
		values, array := TidQualValues(q)
		if array {
			tuples += float64(estimateArrayLength(values[0]))
		} else {
			tuples += float64(len(values))
		}
	}
	startup, perTuple := conjunctsEvalOps(conjuncts)
	_, tidPerTuple := conjunctsEvalOps(quals)
	start := cp.cpuOperatorCost * (startup + tidPerTuple)
	cpu := cp.cpuTupleCost + cp.cpuOperatorCost*(perTuple-tidPerTuple)
	return Cost{Startup: start, Total: start + (cp.randomPageCost+cpu)*tuples}
}

// createTidScanPlan is create_tidscan_plan.
func createTidScanPlan(p *Path) Node {
	id, _, ok := scanLeafFor(p.Rel.baseLeaf)
	if !ok || p.RequiredOuter != 0 || len(p.tidQuals) == 0 {
		panic(fmt.Sprintf("createPlan: PathTidScan over relset %#08x cannot be built", uint32(p.Rel.Relids)))
	}
	// What the scan checks needs no filter: its only condition, or the OR of
	// all of them.
	drop := map[Expr]bool{}
	for _, c := range extractFilterConjuncts(p.Rel.baseLeaf) {
		if slices.Equal(flattenExprOr(c), p.tidQuals) {
			drop[c] = true
		}
	}
	return rewrapLeafDropping(p.Rel.baseLeaf, &TidScan{
		pos: id.pos, Table: id.table, Alias: id.alias, RTID: id.rtid, LockParentOID: id.lockParentOID,
		TidQuals: typedTidQuals(p.tidQuals), schema: id.schema,
		PrivilegeCheckRole: id.privilegeCheckRole, PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
	}, drop)
}

// typedTidQuals gives the string constants of TID quals their type.
func typedTidQuals(quals []Expr) []Expr {
	typed := func(v Expr, target string) Expr {
		if s, ok := v.(*StringConst); ok {
			return &CastExpr{pos: s.pos, Operand: s, TargetType: target, Explicit: true}
		}
		return v
	}
	out := make([]Expr, len(quals))
	for i, q := range quals {
		switch x := q.(type) {
		case *BinaryOp:
			cp := *x
			cp.Left, cp.Right = typed(x.Left, "tid"), typed(x.Right, "tid")
			out[i] = &cp
		case *InExpr:
			cp := *x
			cp.List = make([]Expr, len(x.List))
			target := "tid"
			if isArrayOperand(x) {
				target = "tid[]"
			}
			for j, v := range x.List {
				cp.List[j] = typed(v, target)
			}
			if array := constTidArray(x.List); array != nil && !isArrayOperand(x) {
				cp.List, cp.Quantified, cp.SplicedArray = []Expr{array}, true, false
			}
			out[i] = &cp
		}
	}
	return out
}

// constTidArray is the array constant that a list of constants is folded to; nil
// if there are others in it.
func constTidArray(list []Expr) Expr {
	elems := make([]string, len(list))
	for i, e := range list {
		s, ok := e.(*StringConst)
		if !ok {
			return nil
		}
		elems[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s.Value) + `"`
	}
	text := &StringConst{pos: list[0].Pos(), Value: "{" + strings.Join(elems, ",") + "}"}
	return &CastExpr{pos: text.pos, Operand: text, TargetType: "tid[]", Explicit: true}
}

// ctidSelectivity is eqsel for `ctid = value`: ctid is unique.
func ctidSelectivity(child Node) (float64, bool) {
	if tuples := columnRawRowsForChild(0, child); tuples >= 1 {
		return 1 / tuples, true
	}
	return 0, false
}

// ctidArraySelectivity is scalararraysel for `ctid = ANY (array)`.
func ctidArraySelectivity(e *InExpr, child Node) (float64, bool) {
	if _, isCtid := e.Operand.(*CTIDExpr); !isCtid || !isArrayOperand(e) || e.AllOp || e.NotEqualAny ||
		e.AnyOp != 0 && e.AnyOp != parser.OpEq {
		return 0, false
	}
	one, ok := ctidSelectivity(child)
	return clampProbability(one * float64(estimateArrayLength(e.List[0]))), ok
}

// currentRowScans puts the scan that WHERE CURRENT OF forces in the place of the
// scans of the relation rtid and its members.
func currentRowScans(n Node, rtid int32, scope *rtableScope, cursor string) Node {
	if scan, ok := n.(*SeqScan); ok {
		if scope.markedRel(scan.RTID) != rtid || scan.Table.PartitionMethod != "" { // ONLY of a partitioned table has no rows
			return n
		}
		return &TidScan{pos: scan.pos, Table: scan.Table, Alias: scan.Alias, RTID: scan.RTID, LockParentOID: scan.LockParentOID, CurrentOf: cursor, schema: scan.schema,
			PrivilegeCheckRole: scan.PrivilegeCheckRole, PrivilegeCheckRoleSet: scan.PrivilegeCheckRoleSet}
	}
	return mapPlanChildren(n, func(k Node) Node { return currentRowScans(k, rtid, scope, cursor) })
}
