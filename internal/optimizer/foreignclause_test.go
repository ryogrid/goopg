package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// a JOIN b LEFT JOIN c ON a.x = c.x AND a.y > 0: the second condition goes to
// the join that adds c, even if b comes later.
func TestForeignClausePlacesHeldCondition(t *testing.T) {
	spans, cols := riTestCols(3)
	held := &restrictInfo{clause: &UnaryOp{Op: parser.OpNot, Operand: cols[0]}, relids: 0b111, ecID: noEquivClass, ojHeld: true}
	l := &restrictInfoList{all: []*restrictInfo{held}}
	sj := &SpecialJoinInfo{Jointype: parser.JoinLeft, SynLefthand: 0b011, SynRighthand: 0b100, MinLefthand: 0b001, MinRighthand: 0b100}
	l.foreignClausePlaces([]*SpecialJoinInfo{sj}, spans)
	if held.relids != 0b101 {
		t.Fatalf("relids %b", held.relids)
	}
	if got := l.buildJoinRelRestrictList(0b001, 0b100, sj); len(got) != 1 {
		t.Errorf("%d clauses at the outer join", len(got))
	}
	if got := l.buildJoinRelRestrictList(0b101, 0b010, nil); len(got) != 0 {
		t.Errorf("%d clauses at the join above", len(got))
	}
}

// (a JOIN b) under the nullable side of c: their condition was checked below.
func TestForeignClauseIsNotCheckedAgain(t *testing.T) {
	spans, cols := riTestCols(3)
	list := func() *restrictInfoList { return buildRestrictInfos([]Expr{riLt(cols[0], cols[1])}, 0, spans) }
	sj := &SpecialJoinInfo{Jointype: parser.JoinLeft, SynLefthand: 0b100, SynRighthand: 0b011, MinLefthand: 0b100, MinRighthand: 0b011}
	if got := list().buildJoinRelRestrictList(0b100, 0b011, sj); len(got) != 1 {
		t.Fatalf("%d clauses without foreign tables: the correction can be dropped", len(got))
	}
	l := list()
	l.foreignClausePlaces([]*SpecialJoinInfo{sj}, spans)
	if got := l.buildJoinRelRestrictList(0b100, 0b011, sj); len(got) != 0 {
		t.Errorf("%d clauses again", len(got))
	}
}

func TestKeepWrittenSides(t *testing.T) {
	for _, c := range []struct{ after, want parser.JoinType }{
		{parser.JoinLeft, parser.JoinRight}, {parser.JoinInner, parser.JoinInner}, {parser.JoinAnti, parser.JoinAnti},
	} {
		// a RIGHT JOIN b after it was made b LEFT JOIN a
		item := parser.FromExpr{Base: parser.RangeVar{Name: "b"}, Joins: []parser.JoinExpr{{Type: c.after, Right: parser.RangeVar{Name: "a"}}}}
		keepWrittenSides(&item, parser.RangeVar{Name: "b"})()
		base := "a"
		if c.want == parser.JoinAnti {
			base = "b"
		}
		if item.Joins[0].Type != c.want || item.Base.Name != base {
			t.Errorf("%v: %v from %s", c.after, item.Joins[0].Type, item.Base.Name)
		}
	}
	if hasForeignTable(map[string]*catalog.Table{"a": {}, "b": nil}) || !hasForeignTable(map[string]*catalog.Table{"a": {ForeignServerName: "s"}}) {
		t.Error("hasForeignTable")
	}
}
