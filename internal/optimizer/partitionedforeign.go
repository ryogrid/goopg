package optimizer

import (
	"maps"
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// Joins of foreign partitions that their server can do. The scans of members keep
// the columns of their own tables, so that a join of two of them has another
// layout than the join of the parents: it is a relation of its own, with paths of
// the join of the members that translate its rows.

// foreignPart is a foreign partition, or a join of some.
type foreignPart struct {
	rel *RelOptInfo // with the context of the wrapper
	// columns are the parents' columns by their coordinates, over those of rel.
	columns map[int]Expr
	schema  map[int]SchemaColumn
}

// foreignPartOf is the foreign side of a member of a base relation, or nil.
func foreignPartOf(rel *RelOptInfo) *foreignPart {
	f := &foreignPart{columns: map[int]Expr{}, schema: map[int]SchemaColumn{}}
	if rel.foreign != nil && rel.foreign.Join == nil { // the only partition that is left
		f.rel = rel
		for i, c := range rel.foreign.Scan.schema {
			at := rel.foreign.Offset + i
			f.columns[at] = &ColumnRef{Index: at, Name: c.Name, Type: c.Type}
			f.schema[at] = c
		}
		return f
	}
	if rel.memberScan == nil || rel.memberScan.foreign == nil {
		return nil
	}
	f.rel = rel.memberScan
	for i, c := range rel.memberOf.schema {
		if e, ok := rel.memberOf.column(i); ok {
			f.columns[rel.baseOffset+i] = e
			f.schema[rel.baseOffset+i] = c
		}
	}
	return f
}

// upperInput is the relation as the input of a grouping of it.
func (f *foreignPart) upperInput() *upperInput {
	c := f.rel.foreign
	if c == nil || c.Private == nil {
		return nil
	}
	in := &upperInput{ctx: c, cols: make([]Expr, slices.Max(slices.Collect(maps.Keys(f.columns)))+1)}
	for at, e := range f.columns {
		// What does not come from the server stays nil.
		if col, ok := e.(*ColumnRef); ok {
			if i := c.OutputColumn(col.Index); i >= 0 {
				in.cols[at] = c.OutputRef(i)
			}
		}
	}
	return in
}

// joinForeignMembers asks the wrapper for paths of the join of m1 and m2, which
// is member m. s and clauses are those of forMembers.
func (s *searchCtx) joinForeignMembers(m, m1, m2 *relMember, clauses []*restrictInfo, sj *SpecialJoinInfo) error {
	f1, f2 := m1.foreign, m2.foreign
	if m.foreign != nil || f1 == nil || f2 == nil || !sameForeignServer(f1.rel.foreign, f2.rel.foreign) {
		return nil
	}
	null1, null2 := false, false // the join adds rows of nulls
	switch sizingJointype(sj) {
	case parser.JoinLeft, parser.JoinAnti:
		null2 = true
	case parser.JoinRight:
		null1 = true
	case parser.JoinFull:
		null1, null2 = true, true
	}
	if null1 && !s.dropConstants(f1) || null2 && !s.dropConstants(f2) {
		return nil
	}
	f := &foreignPart{columns: maps.Clone(f1.columns), schema: maps.Clone(f1.schema)}
	maps.Copy(f.columns, f2.columns)
	below := m1.rel.Relids | m2.rel.Relids
	own := *s
	own.fdwDerived = nil
	own.clauses = &restrictInfoList{}
	moved := map[*restrictInfo]*restrictInfo{}
	back := map[Expr]Expr{}
	move := func(ri, original *restrictInfo) bool {
		cp := *ri
		cp.normSelecValid = false
		s.joinClauseSelectivity(&cp) // with the statistics of the partitions
		for _, e := range []*Expr{&cp.clause, &cp.leftKey, &cp.rightKey} {
			if *e == nil {
				continue
			}
			was, ok := *e, false
			if *e, ok = f.translate(was); !ok {
				return false
			}
			back[*e] = was
		}
		moved[original] = &cp
		return true
	}
	for _, ri := range s.clauses.all {
		if ri == nil || !relsOverlap(ri.relids, below) {
			continue
		}
		if !move(ri, ri) {
			return nil
		}
		own.clauses.all = append(own.clauses.all, moved[ri])
	}
	on := make([]*restrictInfo, 0, len(clauses))
	for i, ri := range clauses {
		if ri == nil {
			continue
		}
		original := s.memberClauses[i]
		if moved[original] == nil && !move(ri, original) {
			return nil
		}
		on = append(on, moved[original])
	}
	own.queryPathkeys = nil
	for _, pk := range s.queryPathkeysIn(m.rel) {
		// A column of a relation that is not joined here would be taken for one of
		// the partitions.
		rs, known := relidsOfExpr(SortOperand(pk.Expr), s.itemSpans)
		e, ok := f.translate(pk.Expr)
		if !ok || !known || !relsSubset(rs, m.rel.Relids) {
			own.queryPathkeys = nil
			break
		}
		back[e] = pk.Expr
		pk.Expr = e
		own.queryPathkeys = append(own.queryPathkeys, pk)
	}
	if !joinPublishesInner(sj) {
		f.columns, f.schema = maps.Clone(f1.columns), maps.Clone(f1.schema)
	} else {
		maps.Copy(f.schema, f2.schema)
	}
	f.rel = newRelOptInfo(m.rel.Relids, m.rel.Rows, m.rel.Width)
	f.rel.ConsiderStartup = m.rel.ConsiderStartup
	f.rel.NCols = f1.rel.NCols + f2.rel.NCols
	m.foreign = f
	own.foreignPathkeys = true
	if err := own.addForeignJoinPaths(f.rel, f1.rel, f2.rel, on, sj); err != nil {
		return err
	}
	if len(f.rel.Pathlist) == 0 {
		return nil
	}
	setCheapest(f.rel)
	m.rel.Rows = f.rel.Rows
	t := &appendMember{at: slices.Sorted(maps.Keys(f.columns))}
	for _, at := range t.at {
		t.targets, t.schema = append(t.targets, f.columns[at]), append(t.schema, f.schema[at])
	}
	for _, p := range f.rel.Pathlist {
		keys := slices.Clone(p.Pathkeys)
		for i := range keys {
			if keys[i].Expr = back[keys[i].Expr]; keys[i].Expr == nil {
				keys = nil
				break
			}
		}
		addPath(m.rel, &Path{Kind: PathAppendMember, Rel: m.rel, Children: []*Path{p}, member: t,
			Cost: p.Cost, Rows: p.Rows, Pathkeys: keys, DisabledNodes: p.DisabledNodes,
			RequiredOuter: p.RequiredOuter, ParallelSafe: p.ParallelSafe}, "partitionwise-foreign-join")
	}
	return nil
}

// dropConstants leaves out the columns that do not come from the server, such as
// tableoid: they are computed above its join, where a missing row would have them
// too. It reports false if the statement may read one.
func (s *searchCtx) dropConstants(f *foreignPart) bool {
	known := s.neededColsKnown || s.neededCols[neededBareStarOnlyKey]
	kept := maps.Clone(f.columns)
	for at, e := range f.columns {
		if _, isColumn := e.(*ColumnRef); isColumn {
			continue
		}
		if !known || neededColumnNamedFor(s.neededCols, "", f.schema[at].Name) {
			return false
		}
		delete(kept, at)
	}
	f.columns = kept
	return true
}

// translate is e over the columns of f.rel. Columns of relations that are not
// below it stay.
func (f *foreignPart) translate(e Expr) (Expr, bool) {
	return replaceMemberColumns(e, func(c *ColumnRef) (Expr, bool) {
		if to, ok := f.columns[c.Index]; ok {
			t, isColumn := to.(*ColumnRef)
			if !isColumn {
				return to, true
			}
			cp := *c // with the position: it tells which clause a column is from
			cp.Index = t.Index
			return &cp, true
		}
		return c, true
	})
}
