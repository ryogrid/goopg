package analyzer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// RangeEntry is an entry of the range table as searchRangeTableForCol
// (parse_relation.c) reads it.
type RangeEntry struct {
	Name    string // by which the query knows it
	Columns []catalog.Column
	System  bool // a relation, which has system columns
	// IfLateral and IfQualified: the entry could be referenced in a LATERAL
	// subquery, or with its name before the column.
	IfLateral, IfQualified bool
}

// maxFuzzyDistance is MAX_FUZZY_DISTANCE.
const maxFuzzyDistance = 3

// columnMatch is a column of an entry; its zero value is none.
type columnMatch struct {
	entry  *RangeEntry
	column string
}

// fuzzyMatch is FuzzyAttrMatchState.
type fuzzyMatch struct {
	distance       int
	first, second  columnMatch
	exact1, exact2 *RangeEntry
}

// add is updateFuzzyAttrMatchState: column of e is a candidate for want, with
// penalty for the name of the entry.
func (m *fuzzyMatch) add(penalty int, e *RangeEntry, column, want string) {
	if penalty > m.distance || column == "" {
		return
	}
	// More than half of the characters would be different.
	d := Levenshtein(column, want)
	if d > len(want)/2 {
		return
	}
	d += penalty
	switch {
	case d < m.distance:
		m.distance, m.first, m.second = d, columnMatch{e, column}, columnMatch{}
	case d > m.distance:
	case m.second.entry != nil:
		// Too many at this distance. Only a better one counts from here on.
		m.first, m.second = columnMatch{}, columnMatch{}
	case m.first.entry != nil:
		m.second = columnMatch{e, column}
	}
}

// MissingColumn is errorMissingColumn (parse_relation.c) without the message:
// the detail and the hint for a column that cannot be read. entries are those
// of the query, then those of the queries around it; table is "" for a name
// without a qualifier.
func MissingColumn(table, column string, entries []RangeEntry) (detail, hint string) {
	m := fuzzyMatch{distance: maxFuzzyDistance + 1}
	for i := range entries {
		e := &entries[i]
		penalty := 0
		if table != "" {
			penalty = Levenshtein(table, e.Name)
		}
		exact := false
		for _, c := range e.Columns {
			exact = exact || c.Name == column
			m.add(penalty, e, c.Name, column)
		}
		if !exact && e.System {
			_, exact = catalog.SystemColumnType(column)
		}
		if exact && penalty == 0 {
			if m.exact1 == nil {
				m.exact1 = e
			} else {
				m.exact2 = e
			}
		}
	}
	const perhaps = "Perhaps you meant to reference the column \"%s.%s\""
	switch {
	case m.exact2 != nil:
		detail = fmt.Sprintf("There are columns named \"%s\", but they are in tables that cannot be referenced from this part of the query.", column)
		if table == "" {
			hint = "Try using a table-qualified name."
		}
	case m.exact1 != nil:
		detail = fmt.Sprintf("There is a column named \"%s\" in table \"%s\", but it cannot be referenced from this part of the query.", column, m.exact1.Name)
		if m.exact1.IfLateral {
			hint = "To reference that column, you must mark this subquery with LATERAL."
		} else if table == "" && m.exact1.IfQualified {
			hint = "To reference that column, you must use a table-qualified name."
		}
	case m.second.entry != nil:
		hint = fmt.Sprintf(perhaps+" or the column \"%s.%s\".", m.first.entry.Name, m.first.column, m.second.entry.Name, m.second.column)
	case m.first.entry != nil:
		hint = fmt.Sprintf(perhaps+".", m.first.entry.Name, m.first.column)
	}
	return detail, hint
}

// Levenshtein is varstr_levenshtein with a cost of 1 for each change: the
// distance in characters, not in bytes.
func Levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			sub := prev[j-1]
			if ra[i-1] != rb[j-1] {
				sub++
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, sub)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// errorMissingColumn is the error for a column that no visible relation has.
func errorMissingColumn(x *parser.ColumnRef, ctx *scope) *AnalyzeError {
	name := fmt.Sprintf("\"%s\"", x.Column)
	if x.Table != "" {
		name = x.Table + "." + x.Column
	}
	err := analyzeError(x.Pos(), "42703", fmt.Sprintf("column %s does not exist", name))
	err.Detail, err.Hint = MissingColumn(x.Table, x.Column, rangeTable(ctx))
	return err
}

// rangeTable are the entries of the query of ctx and of those around it, in the
// order in which PostgreSQL adds them. A join is none: its columns are those of
// its relations.
func rangeTable(ctx *scope) []RangeEntry {
	var out []RangeEntry
	add := func(r scopeRel, ifLateral bool) {
		if r.joinAlias || r.rowVersion {
			return
		}
		out = append(out, RangeEntry{Name: r.refname(), Columns: r.table.Columns, System: scopeRelIsRelation(r), IfLateral: ifLateral, IfQualified: r.qualifiedOnly || r.belowJoin})
	}
	for cur := ctx; cur != nil; cur = cur.parent {
		for i := 0; i <= len(cur.rels); i++ {
			for _, h := range cur.hidden {
				if h.at == i || i == len(cur.rels) && h.at > i {
					add(h.scopeRel, h.ifLateral)
				}
			}
			if i < len(cur.rels) {
				add(cur.rels[i], false)
			}
		}
		out = append(out, armEntries(cur.arms, cur)...)
	}
	return out
}

// armEntries are the entries of the arms of a set operation in the query that
// has it.
func armEntries(arms []*parser.SelectStmt, ctx *scope) []RangeEntry {
	var out []RangeEntry
	for i, arm := range arms {
		name := fmt.Sprintf("*SELECT* %d", i+1)
		// It is analyzed already, so there is no error.
		tbl, err := synthesizeSubqueryTable(ctx.cat, parser.RangeVar{Alias: name, Subquery: arm}, &scope{cat: ctx.cat, parent: ctx.parent, ctes: ctx.ctes})
		if err == nil {
			out = append(out, RangeEntry{Name: name, Columns: tbl.Columns})
		}
	}
	return out
}

// SetOpEntries are the entries that the ORDER BY of the set operation s has,
// for MissingColumn.
func SetOpEntries(s *parser.SelectStmt, cat catalog.Catalog, ctes map[string]*catalog.Table) []RangeEntry {
	ctx := &scope{cat: cat, parent: outerScopeOf(cat), ctes: ctes}
	op := *s
	op.With, op.OrderBy, op.Limit, op.Offset = nil, nil, nil, nil
	return append(armEntries(operandArms(&op), ctx), rangeTable(ctx.parent)...)
}

// setOpArms are the queries that the set operation of s combines: a tree of
// operations is one query level (transformSetOperationTree).
func setOpArms(s *parser.SelectStmt) []*parser.SelectStmt {
	if s.SetOp == nil {
		return []*parser.SelectStmt{s}
	}
	left := *s
	left.SetOp, left.With, left.OrderBy, left.Limit, left.Offset = nil, nil, nil, nil, nil
	return append(operandArms(&left), operandArms(s.SetOp.Right)...)
}

func operandArms(s *parser.SelectStmt) []*parser.SelectStmt {
	if s.SetOp == nil && s.SetOpOperand != nil && len(s.OrderBy) == 0 && s.Limit == nil && s.Offset == nil {
		return operandArms(s.SetOpOperand)
	}
	if s.With != nil || len(s.OrderBy) > 0 || s.Limit != nil || s.Offset != nil {
		return []*parser.SelectStmt{s}
	}
	return setOpArms(s)
}
