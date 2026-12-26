package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// levelColumn stands for a set-returning call that a ProjectSet below computes.
type levelColumn struct {
	writtenCall
	value *ColumnRef
}

type writtenCall struct{ parser.Expr }

// selectListSets is buildSelectSrfProjectSet for sets in the arguments of sets, too.
// As in split_pathtarget_at_srfs, all sets that have none in their arguments make
// the rows of a first ProjectSet, over which the others are computed.
func selectListSets(s *parser.SelectStmt, child Node, ctx *resolveContext, agg *aggregateSurface, win *windowSurface, cat catalog.Catalog) (*ProjectSet, error) {
	noSet := map[string]bool{} // calls whose arguments select a function without a set
	isSet := func(fc *parser.FuncCall) bool { return isSetCall(fc, cat) && !noSet[qualifiedGroupKey(fc)] }
	level, below := s, child
	for {
		var sets []parser.ResTarget
		var keys []string
		nested := false
		for _, t := range level.Targets {
			visitSets(t.Expr, cat, isSet, func(fc *parser.FuncCall, inner bool) parser.Expr {
				if !inner {
					nested = true
				} else if k := qualifiedGroupKey(fc); !slices.Contains(keys, k) {
					keys = append(keys, k)
					sets = append(sets, parser.ResTarget{Alias: fmt.Sprintf("s%d", len(sets)), Expr: fc})
				}
				return nil
			})
		}
		if !nested {
			break
		}
		set, err := buildSelectSrfProjectSet(&parser.SelectStmt{Targets: sets}, below, ctx, agg, win, cat)
		if err != nil {
			return nil, err
		}
		known := len(noSet)
		for i := range sets {
			if set == nil || set.OtherExprs[i] != nil {
				noSet[keys[i]] = true
			}
		}
		if len(noSet) > known {
			continue
		}
		width := len(below.Output())
		set.keepInput(below.Output())
		set.overSet = below != child
		next := *level
		next.Targets = slices.Clone(level.Targets)
		for i, t := range next.Targets {
			e := visitSets(t.Expr, cat, isSet, func(fc *parser.FuncCall, inner bool) parser.Expr {
				if !inner {
					return nil
				}
				at := width + slices.Index(keys, qualifiedGroupKey(fc))
				return &levelColumn{writtenCall{fc}, &ColumnRef{pos: fc.Pos(), Index: at, Name: set.schema[at].Name, Type: set.schema[at].Type}}
			})
			if e != t.Expr {
				next.Targets[i].Alias, next.Targets[i].Expr = parser.OutputName(t), e
			}
		}
		level, below = &next, set
	}
	top, err := buildSelectSrfProjectSet(level, below, ctx, agg, win, cat)
	if err != nil || below == child {
		return top, err
	}
	if top == nil { // no call around a set makes one itself
		return buildSelectSrfProjectSet(s, child, ctx, agg, win, cat)
	}
	top.overSet = true
	return top, nil
}

// visitSets calls f for the set-returning calls of e that belong to its query and
// puts what f returns, unless that is nil, in their place. inner tells that no
// argument has a set. The arguments of aggregates and window functions, which
// cannot have any, are left out.
func visitSets(e parser.Expr, cat catalog.Catalog, isSet func(*parser.FuncCall) bool, f func(fc *parser.FuncCall, inner bool) parser.Expr) parser.Expr {
	return replaceWritten(e, func(e parser.Expr) parser.Expr {
		if c, ok := e.(*levelColumn); ok {
			return c
		}
		fc, ok := e.(*parser.FuncCall)
		if !ok {
			return nil
		}
		if fc.Over != nil || isAggCall(fc, cat) {
			return fc
		}
		if !isSet(fc) {
			return nil
		}
		inner := true
		for _, a := range fc.Args {
			visitSets(a, cat, isSet, func(*parser.FuncCall, bool) parser.Expr {
				inner = false
				return nil
			})
		}
		return f(fc, inner)
	})
}

// keepInput puts the columns of the input before those of x.
func (x *ProjectSet) keepInput(input Schema) {
	width := len(input)
	for i := range x.SrfCols {
		if c := &x.SrfCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range x.UnnestCols {
		if c := &x.UnnestCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range x.RegexpMatchesCols {
		if c := &x.RegexpMatchesCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range x.UserSrfCols {
		if c := &x.UserSrfCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range x.Wrappers {
		x.Wrappers[i].OutCol += width
	}
	others := make([]Expr, width, width+len(x.OtherExprs))
	for i, c := range input {
		others[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	x.OtherExprs = append(others, x.OtherExprs...)
	x.schema = append(input[:width:width], x.schema...)
}

// setInput makes n the input of x and of the ProjectSets below that belong to it.
// presorted tells that n has the order of the statement.
func (x *ProjectSet) setInput(n Node, presorted bool) {
	for x.presorted = presorted; x.overSet; x.presorted = presorted {
		x = x.Child.(*ProjectSet)
	}
	x.Child = n
}

// SetsBelow is the ProjectSet that computes the sets in the arguments of those of x.
func (x *ProjectSet) SetsBelow() *ProjectSet {
	if !x.overSet {
		return nil
	}
	below, _ := x.Child.(*ProjectSet)
	return below
}
