package optimizer

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// setColumns is the relation of the columns that expandSetsBelow adds. No
// statement can write the name.
const setColumns = "\x00sets"

// expandSetsBelow computes the set-returning functions that the rows are grouped
// or partitioned by below the grouping: in PostgreSQL they are part of the target
// of its input (make_group_input_target, make_window_input_target), over which
// comes a ProjectSet. The statement returned reads their columns instead.
func expandSetsBelow(s *parser.SelectStmt, node Node, ctx *resolveContext, cat catalog.Catalog) (*parser.SelectStmt, Node, *resolveContext, error) {
	var sets []parser.ResTarget
	var keys []string
	var bound map[string]bool // the parserExprKeys of sets
	find := func(e parser.Expr) int {
		if !bound[parserExprKey(e)] {
			return -1
		}
		return slices.Index(keys, boundGroupKey(e, ctx))
	}
	add := func(e parser.Expr) {
		if returnsSet(e, cat) && find(e) < 0 {
			if bound == nil {
				bound = map[string]bool{}
			}
			bound[parserExprKey(e)] = true
			keys = append(keys, boundGroupKey(e, ctx))
			sets = append(sets, parser.ResTarget{Alias: fmt.Sprintf("s%d", len(sets)), Expr: e})
		}
	}
	groupBy := slices.Clone(s.GroupBy)
	names := selectListNames{s.Targets, func(ts []parser.ResTarget) ([]Expr, Schema, error) { return resolveTargets(ts, ctx) }}
	for i, g := range groupBy {
		if cr, name := g.(*parser.ColumnRef); name && (cr.Table != "" || cr.Schema != "" || groupByNameIsInputColumn(cr.Column, ctx)) {
			continue
		}
		written, _, err := names.find(g, "GROUP BY")
		if err != nil {
			return nil, nil, nil, err
		}
		if written == nil {
			written = g
		}
		if own, err := ownAggCall(written, ctx, cat); err != nil {
			return nil, nil, nil, err
		} else if own == nil && returnsSet(written, cat) {
			groupBy[i] = written
			add(written)
		}
	}
	if !needsAggregateStage(s, ctx, cat) {
		// Else the windows are above the grouping.
		calls, err := collectWindowCalls(s)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, c := range calls {
			for _, p := range c.Over.PartitionBy {
				add(p)
			}
			for _, o := range c.Over.OrderBy {
				add(o.Expr)
			}
		}
	}
	if len(sets) == 0 {
		return s, node, ctx, nil
	}

	set, err := buildSelectSrfProjectSet(&parser.SelectStmt{Targets: sets}, node, ctx, nil, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	if set == nil { // the types of the arguments tell that they are no sets
		return s, node, ctx, nil
	}
	input := node.Output()
	width := len(input)
	for i := range set.SrfCols {
		if c := &set.SrfCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range set.UnnestCols {
		if c := &set.UnnestCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range set.RegexpMatchesCols {
		if c := &set.RegexpMatchesCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range set.UserSrfCols {
		if c := &set.UserSrfCols[i]; !c.Wrapped {
			c.ColIdx += width
		}
	}
	for i := range set.Wrappers {
		set.Wrappers[i].OutCol += width
	}
	others := make([]Expr, width, width+len(sets))
	for i, c := range input {
		others[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	set.OtherExprs = append(others, set.OtherExprs...)
	columns := make([]catalog.Column, len(set.schema))
	for i, c := range set.schema {
		columns[i] = catalog.Column{Name: c.Name, Type: c.Type, Ordinal: i}
	}
	set.schema = append(input[:width:width], set.schema...)

	below := *ctx
	below.schema = set.schema
	below.bindings = append(ctx.bindings[:len(ctx.bindings):len(ctx.bindings)],
		rangeBinding{table: &catalog.Table{Name: setColumns, Columns: columns}, alias: setColumns, offset: width, qualifiedOnly: true})

	read := func(e parser.Expr) parser.Expr {
		if at := find(e); at >= 0 {
			return parser.NewColumnRef(e.Pos(), []string{setColumns, sets[at].Alias})
		}
		return nil
	}
	c := *s
	c.GroupBy = groupBy
	c.Targets = slices.Clone(s.Targets)
	for i, t := range c.Targets {
		if e := replaceWritten(t.Expr, read); e != t.Expr {
			c.Targets[i].Alias, c.Targets[i].Expr = parser.OutputName(t), e
		}
	}
	for i, g := range c.GroupBy {
		c.GroupBy[i] = replaceWritten(g, read)
	}
	c.OrderBy = slices.Clone(s.OrderBy)
	for i, o := range c.OrderBy {
		c.OrderBy[i].Expr = replaceWritten(o.Expr, read)
	}
	c.DistinctOn = slices.Clone(s.DistinctOn)
	for i, d := range c.DistinctOn {
		c.DistinctOn[i] = replaceWritten(d, read)
	}
	return &c, set, &below, nil
}

// replaceWritten returns e with what f gives for its parts, except in
// subqueries. It is e itself if f gives nil for all of them.
func replaceWritten(e parser.Expr, f func(parser.Expr) parser.Expr) parser.Expr {
	if e == nil {
		return nil
	}
	v, changed := replacedIn(reflect.ValueOf(&e).Elem(), f)
	if !changed {
		return e
	}
	return v.Interface().(parser.Expr)
}

func replacedIn(v reflect.Value, f func(parser.Expr) parser.Expr) (reflect.Value, bool) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return v, false
		}
		if _, subquery := v.Interface().(*parser.SelectStmt); subquery {
			return v, false
		}
		if v.Kind() == reflect.Interface {
			if e, ok := v.Interface().(parser.Expr); ok {
				if n := f(e); n != nil {
					return reflect.ValueOf(&n).Elem(), true
				}
			}
		}
		in, changed := replacedIn(v.Elem(), f)
		if !changed {
			return v, false
		}
		out := reflect.New(v.Type()).Elem()
		if v.Kind() == reflect.Interface {
			out.Set(in)
		} else {
			out.Set(reflect.New(v.Type().Elem()))
			out.Elem().Set(in)
		}
		return out, true
	case reflect.Struct:
		out, changed := v, false
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			if n, ok := replacedIn(v.Field(i), f); ok {
				if !changed {
					out, changed = reflect.New(v.Type()).Elem(), true
					out.Set(v)
				}
				out.Field(i).Set(n)
			}
		}
		return out, changed
	case reflect.Slice:
		out, changed := v, false
		for i := 0; i < v.Len(); i++ {
			if n, ok := replacedIn(v.Index(i), f); ok {
				if !changed {
					out, changed = reflect.MakeSlice(v.Type(), v.Len(), v.Len()), true
					reflect.Copy(out, v)
				}
				out.Index(i).Set(n)
			}
		}
		return out, changed
	}
	return v, false
}

// SetCalls returns the calls of a ProjectSet over a select list by output column,
// and by slot those that are part of an expression (Wrappers).
func (n *ProjectSet) SetCalls() (columns, slots map[int]*FuncCall) {
	columns, slots = map[int]*FuncCall{}, map[int]*FuncCall{}
	put := func(at int, wrapped bool, name string, args ...Expr) {
		for len(args) > 0 && args[len(args)-1] == nil {
			args = args[:len(args)-1]
		}
		if wrapped {
			slots[at] = &FuncCall{Name: name, Args: args}
		} else {
			columns[at] = &FuncCall{Name: name, Args: args}
		}
	}
	for _, c := range n.SrfCols {
		put(c.ColIdx, c.Wrapped, "generate_series", c.Start, c.Stop, c.Step, c.Zone)
	}
	for _, c := range n.UnnestCols {
		if fc, ok := c.ArrExpr.(*FuncCall); ok && c.FuncName != "" {
			put(c.ColIdx, c.Wrapped, c.FuncName, fc.Args...)
			continue
		}
		put(c.ColIdx, c.Wrapped, "unnest", c.ArrExpr)
	}
	for _, c := range n.RegexpMatchesCols {
		put(c.ColIdx, c.Wrapped, "regexp_matches", c.StringExpr, c.PatternExpr, c.FlagsExpr)
	}
	for _, c := range n.UserSrfCols {
		name := "srf"
		if c.Routine != nil {
			name = c.Routine.Name
		}
		put(c.ColIdx, c.Wrapped, name, c.Args...)
	}
	return columns, slots
}

// entry is EntryOf for a ProjectSet without a Result above.
func (n *ProjectSet) entry(i int) (OutputEntry, bool) {
	if !isSelectListProjectSet(n) || ProjectSetNeedsResult(n) {
		return OutputEntry{}, false
	}
	if i < len(n.OtherExprs) && n.OtherExprs[i] != nil {
		var home Node = n
		if n.presorted { // make_sort_input_target leaves only the sets for later
			home = projector(n.Child)
		}
		return exprEntry(n.OtherExprs[i], n.Child, home)
	}
	columns, _ := n.SetCalls()
	if columns[i] == nil {
		return OutputEntry{}, false
	}
	return OutputEntry{Expr: columns[i], Over: sameRow(n.Child), Home: n, Type: &n.schema[i].Type}, true
}

// setList is targetWalker.walk for x.
func (w *targetWalker) setList(x *ProjectSet, need, extra []OutputEntry) []OutputEntry {
	// The keys of the query's groups and windows are in its list.
	switch below := projector(x.Child).(type) {
	case *Aggregate:
		need = w.groupedBelow(need, below)
	case *WindowAgg:
		need = addEntries(w.groupedBelow(need, below), w.allWindowKeys(below)...)
	}
	var sets, others []OutputEntry
	columns, _ := x.SetCalls()
	for i := range x.schema {
		if columns[i] != nil {
			e, _ := x.entry(i)
			sets = append(sets, e)
		}
	}
	// split_pathtarget_at_srfs: first what the sets read.
	var input []OutputEntry
	for _, e := range need {
		if hasEntry(sets, e) {
			input = w.inputs(input, e, x)
		} else {
			others = append(others, e)
		}
	}
	w.walk(x.Child, addEntries(input, w.inputsOf(others, x)...), extra, 0, true)
	return need
}
