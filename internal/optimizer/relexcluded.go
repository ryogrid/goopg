package optimizer

import (
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Relations that need no scan as no row can fulfil their conditions
// (relation_excluded_by_constraints).

// ConstraintExclusion is `constraint_exclusion`.
type ConstraintExclusion int8

const (
	ConstraintExclusionPartition ConstraintExclusion = iota // only for the members of an append relation
	ConstraintExclusionOn
	ConstraintExclusionOff
)

// ConstraintExclusionNamed reads the setting, whose values are partition, on and
// off and what a boolean can be.
func ConstraintExclusionNamed(v string) ConstraintExclusion {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "yes", "1":
		return ConstraintExclusionOn
	case "off", "false", "no", "0":
		return ConstraintExclusionOff
	}
	return ConstraintExclusionPartition
}

// applies says whether conditions are tested against each other and against the
// constraints of a relation, member telling if that belongs to an append relation.
func (c ConstraintExclusion) applies(member bool) bool {
	return c == ConstraintExclusionOn || c == ConstraintExclusionPartition && member
}

// checkParseCache has the CHECK constraints as they were parsed, by their text.
var checkParseCache sync.Map // string -> parser.Expr

func parsedCheck(text string) parser.Expr {
	if e, ok := checkParseCache.Load(text); ok {
		return e.(parser.Expr)
	}
	e, err := parser.ParseExpr(text)
	if err != nil || e == nil {
		return nil
	}
	checkParseCache.Store(text, e)
	return e
}

// collatedColumn says whether column c of tbl has a collation of its own.
func collatedColumn(tbl *catalog.Table) func(*ColumnRef) bool {
	return func(c *ColumnRef) bool {
		return tbl == nil || c.Index < 0 || c.Index >= len(tbl.Columns) || !sameCollation(tbl.Columns[c.Index].Collation, "")
	}
}

// immutableClause is !contain_mutable_functions.
func immutableClause(e Expr, cat catalog.Catalog) bool {
	return exprClass(e, cat, true) == argImmutable
}

// contradictory reports whether clauses, of one relation, refute each other.
func (p *prover) contradictory(clauses []Expr) bool {
	var safe []Expr
	for _, c := range clauses {
		if immutableClause(c, p.cat) {
			safe = append(safe, p.prepare(c))
		}
	}
	all := combineAnd(safe)
	return all != nil && p.refutes(all, all, true)
}

// constraints returns what the valid constraints of tbl say, prepared. children: also
// of the rows of its children.
func (p *prover) constraints(tbl *catalog.Table, children bool) []Expr {
	var constraints []Expr
	for i, text := range tbl.CheckConstraints {
		if i < len(tbl.NamedChecks) {
			if n := tbl.NamedChecks[i]; n.NotValid || n.NotEnforced || n.NoInherit && children {
				continue
			}
		}
		parsed := parsedCheck(text)
		if parsed == nil {
			continue
		}
		e, err := ResolveExprOver(parsed, p.im, "", []*catalog.Table{tbl}, []string{""})
		if err != nil || e == nil {
			continue
		}
		for _, c := range splitAnd(p.prepare(FoldConstants(e))) {
			if immutableClause(c, p.cat) {
				constraints = append(constraints, c)
			}
		}
	}
	if !children {
		for i, c := range tbl.Columns {
			notValid := slices.ContainsFunc(tbl.NotNullConstraints, func(n catalog.NamedNotNullConstraint) bool { return n.ColName == c.Name && n.NotValid })
			if c.NotNull && !c.Dropped && !notValid {
				constraints = append(constraints, &IsNullExpr{Operand: &ColumnRef{Index: i, Name: c.Name, Type: c.Type}, Negated: true})
			}
		}
	}
	return constraints
}

// ImpliedByConstraints is PartConstraintImpliedByRelConstraint: do the constraints of
// tbl, as they stand, leave only rows for which cond, over its columns, is not false?
func ImpliedByConstraints(cat catalog.Catalog, tbl *catalog.Table, cond string) bool {
	p := newProver(cat, collatedColumn(tbl))
	if p == nil {
		return false
	}
	parsed, err := parser.ParseExpr(cond)
	if err != nil || parsed == nil {
		return false
	}
	e, err := ResolveExprOver(parsed, p.im, "", []*catalog.Table{tbl}, []string{""})
	if err != nil || e == nil {
		return false
	}
	clause := combineAnd(p.constraints(tbl, false))
	return clause != nil && p.implies(clause, p.prepare(FoldConstants(e)), true)
}

// excludes reports whether clauses, over the columns of tbl, refute its
// constraints. children: its children are scanned too.
func (p *prover) excludes(tbl *catalog.Table, clauses []Expr, children bool) bool {
	predicate := combineAnd(p.constraints(tbl, children))
	if predicate == nil {
		return false
	}
	prepared := make([]Expr, len(clauses))
	for i, c := range clauses {
		prepared[i] = p.prepare(c)
	}
	return p.refutes(combineAnd(prepared), predicate, false)
}

// relExcluded is relation_excluded_by_constraints for the scan n of a FROM item
// that is not an append relation. clauses are its conditions, over its output.
func relExcluded(n Node, clauses []Expr, member bool, cat catalog.Catalog, mode ConstraintExclusion) bool {
	if len(clauses) == 0 || !mode.applies(member) {
		return false
	}
	tbl := scannedTable(n)
	p := newProver(cat, collatedColumn(tbl))
	if p == nil {
		return false
	}
	if p.contradictory(clauses) {
		return true
	}
	if tbl == nil || tbl.OID == 0 || len(tbl.PartitionKey) > 0 {
		return false
	}
	if p.excludes(tbl, clauses, false) {
		return true
	}
	return !member && outsideOwnPartition(cat, tbl, clauses)
}

// outsideOwnPartition tests the partition constraint of a partition that the
// statement names: would the scan of its root leave it out?
func outsideOwnPartition(cat catalog.Catalog, tbl *catalog.Table, clauses []Expr) bool {
	root := tbl
	for range 64 {
		parent := partitionParentOf(cat, root)
		if parent == nil {
			break
		}
		root = parent
	}
	if root == tbl {
		return false
	}
	return !prunePartitions(cat, nil, root, clausesFor(clauses, tbl, root), pruneInPlanner).has(tbl)
}

// excludedMembers returns the members of the append relation of root, with these
// tables, whose constraints preds refute. preds are over the columns of root.
func excludedMembers(root *catalog.Table, tables []*catalog.Table, preds []Expr, cat catalog.Catalog, mode ConstraintExclusion) map[*catalog.Table]bool {
	if len(preds) == 0 || !mode.applies(true) {
		return nil
	}
	p := newProver(cat, collatedColumn(root))
	if p == nil {
		return nil
	}
	out := map[*catalog.Table]bool{}
	all := p.contradictory(preds)
	for _, t := range tables {
		if all {
			out[t] = true
			continue
		}
		clauses := preds
		if t != root {
			clauses = clausesFor(preds, root, t)
		}
		p.collated = collatedColumn(t)
		if len(clauses) > 0 && p.excludes(t, clauses, false) {
			out[t] = true
		}
	}
	return out
}

// scopeRel is a FROM item whose rows the result of a scope is made of, without
// rows of NULLs in its place.
type scopeRel struct {
	node Node
	at   int // its first column in the output of the scope
}

// scopeExcluded reports whether a SELECT has no rows because conditions of its
// inner joins and its WHERE clause, pred, contradict each other, or leave nothing
// of one of its relations. n is the join tree as written.
func scopeExcluded(n Node, pred Expr, member bool, cat catalog.Catalog, mode ConstraintExclusion) bool {
	clauses := splitAnd(pred)
	var rels []scopeRel
	var gather func(n Node, at int)
	gather = func(n Node, at int) {
		j, ok := n.(*Join)
		if !ok {
			rels = append(rels, scopeRel{n, at})
			return
		}
		switch j.Type {
		case JoinTypeInner, JoinTypeCross:
			for _, c := range splitAnd(j.Predicate) {
				if at != 0 {
					if c, ok = shiftColumns(c, at); !ok {
						continue
					}
				}
				clauses = append(clauses, c)
			}
			gather(j.Left, at)
			gather(j.Right, at+len(j.Left.Output()))
		case JoinTypeLeft, JoinTypeSemi, JoinTypeAnti:
			gather(j.Left, at)
		}
	}
	gather(n, 0)
	if contradictoryClasses(clauses, cat) {
		return true
	}
	if !mode.applies(member) {
		return false
	}
	for _, r := range rels {
		if relExcluded(r.node, clausesOn(clauses, r.at, len(r.node.Output())), member, cat, mode) {
			return true
		}
	}
	return false
}

// excludeLeaf replaces a leaf of the join search by an empty relation if its
// conditions allow no row. local are those the search has for it, in the
// coordinates of the join.
func excludeLeaf(n Node, local []Expr, at rangeBinding, cat catalog.Catalog, mode ConstraintExclusion) Node {
	clauses := make([]Expr, len(local))
	for i, p := range local {
		clauses[i] = localizeExprToLeaf(p, at)
	}
	scan := n
	for {
		f, ok := scan.(*Filter)
		if !ok {
			break
		}
		clauses = append(clauses, splitAnd(f.Predicate)...)
		scan = f.Child
	}
	if contradictoryClasses(clauses, cat) || relExcluded(scan, clauses, false, cat, mode) {
		return dummyRelResult(scan)
	}
	return n
}

// clausesOn returns the clauses that read only the width columns from at on, as
// clauses over these.
func clausesOn(clauses []Expr, at, width int) []Expr {
	var out []Expr
	for _, c := range clauses {
		reads, other := false, false
		done := walkExprRefs(c, scopeVeto, exprVisitor{Visit: func(e Expr) bool {
			if r, ok := e.(*ColumnRef); ok {
				in := r.Index >= at && r.Index < at+width
				reads, other = reads || in, other || !in
			}
			return true
		}})
		if !done || !reads || other {
			continue
		}
		if at != 0 {
			var ok bool
			if c, ok = shiftColumns(c, -at); !ok {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

// contradictoryClasses reports whether equalities put two different constants
// into one equivalence class. PostgreSQL finds that whatever constraint_exclusion
// says: generate_base_implied_equalities_const equates the constants.
func contradictoryClasses(clauses []Expr, cat catalog.Catalog) bool {
	// Nearly every statement stops here.
	equalities, constants := 0, 0
	for _, c := range clauses {
		if b, ok := c.(*BinaryOp); ok && b.Op == parser.OpEq {
			equalities++
			if !exprContainsColumnRef(b.Left) || !exprContainsColumnRef(b.Right) {
				constants++
			}
		}
	}
	if equalities < 2 || constants < 2 {
		return false
	}
	p := newProver(cat, nil)
	if p == nil {
		return false
	}
	type class struct {
		parent    *class
		constants []Expr
	}
	classes := map[string]*class{}
	find := func(key, as string) *class {
		key = as + " " + key
		c := classes[key]
		if c == nil {
			c = &class{}
			classes[key] = c
		}
		for c.parent != nil {
			c = c.parent
		}
		return c
	}
	member := func(e Expr) bool { return exprContainsColumnRef(e) && immutableClause(e, cat) }
	for _, e := range clauses {
		c, ok := p.comparison(e)
		if !ok || c.op != parser.OpEq {
			continue
		}
		if !member(c.left) {
			c.commute()
		}
		if !member(c.left) {
			continue
		}
		left := find(c.leftKey, c.as)
		if member(c.right) {
			if right := find(c.rightKey, c.as); right != left {
				right.parent = left
				left.constants = append(left.constants, right.constants...)
			}
		} else if v, ok := p.constant(c.right, c.own, c.as); ok && !isNullConstExpr(v) {
			left.constants = append(left.constants, v)
		}
		if len(left.constants) < 2 {
			continue
		}
		for _, v := range left.constants[1:] {
			if differ, ok := p.evalConst(&BinaryOp{Op: parser.OpNe, Left: left.constants[0], Right: v}); ok && differ {
				return true
			}
		}
	}
	return false
}
