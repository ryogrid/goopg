package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The corrections in this file hold for all queries, but plans without foreign
// tables are left as they are for now.

// hasForeignTable reports whether one of the tables is a foreign table.
func hasForeignTable(tables map[string]*catalog.Table) bool {
	for _, t := range tables {
		if t != nil && t.ForeignServerName != "" {
			return true
		}
	}
	return false
}

// keepWrittenSides returns a function that gives the first join of item its
// sides back after RIGHT was turned into LEFT, unless it became an antijoin. The
// relations are numbered in the order written, in the plan and in the special
// joins made of the chain.
func keepWrittenSides(item *parser.FromExpr, right parser.RangeVar) func() {
	return func() {
		first := &item.Joins[0]
		if rangeVarPrimaryName(first.Right) == rangeVarPrimaryName(right) || first.Type == parser.JoinAnti {
			return
		}
		item.Base, first.Right = first.Right, item.Base
		if first.Type == parser.JoinLeft {
			first.Type = parser.JoinRight
		}
	}
}

// foreignClausePlaces makes each clause apply at one join only, as upstream. A
// remote join does not return the columns of the clauses it checked, so they
// cannot be checked once more above it (nullableSideFilters).
//
// A condition of an outer join on its preserved side belongs to the join that
// adds the nullable side (required_relids). With the whole syntactic scope as
// relids it went to a later join if the search changed the order.
func (l *restrictInfoList) foreignClausePlaces(sjis []*SpecialJoinInfo, spans []leafSpan) {
	l.foreign = true
	for _, ri := range l.all {
		if !ri.ojHeld {
			continue
		}
		own, ok := relidsOfExpr(ri.clause, spans)
		if !ok {
			continue
		}
		for _, sj := range sjis {
			if (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinAnti) && sj.SynLefthand|sj.SynRighthand == ri.relids {
				ri.relids = own | sj.MinLefthand | sj.MinRighthand
				break
			}
		}
	}
}

// semiAcrossOuterJoin reports a semijoin whose condition reads the nullable side
// of an outer join. If its right side is made unique and joined first, the
// condition is left for the outer join. There it has to be a filter, but is
// taken for one of the ON conditions.
func (s *searchCtx) semiAcrossOuterJoin(semi *SpecialJoinInfo) bool {
	if s.clauses == nil || !s.clauses.foreign {
		return false
	}
	for _, sj := range s.joinInfoList {
		if (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinFull) && relsOverlap(sj.SynRighthand, semi.SynLefthand|semi.MinLefthand) {
			return true
		}
	}
	return false
}
