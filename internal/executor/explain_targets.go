package executor

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// The Output lines of EXPLAIN VERBOSE, from the target lists that the planner
// derives (optimizer.PlanTargets).

// targetList is the Output of n, or false if its target list is not known.
func (reg *subPlanReg) targetList(n optimizer.Node, qualify bool) ([]string, bool) {
	if reg.names() == nil || reg.root == nil {
		return nil, false
	}
	if _, ok := n.(*optimizer.BitmapIndexScan); ok {
		return nil, true // it returns no rows
	}
	reg.findTargets()
	if _, ok := reg.targets[n]; !ok {
		return nil, false
	}
	if so, isSetOp := n.(*optimizer.SetOp); isSetOp && setOpRendersAsAppend(so) {
		return nil, true // "The tlist of an Append isn't real helpful"
	}
	if _, ok := n.(*optimizer.RecursiveUnion); ok {
		return nil, true
	}
	return reg.listText(reg.targets[n], n, qualify), true
}

func (reg *subPlanReg) listText(list []optimizer.OutputEntry, at optimizer.Node, qualify bool) []string {
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = reg.entryText(e, at, qualify)
	}
	return out
}

// theHash stands for the Hash node, which goopg's plans do not have.
var theHash = &optimizer.Result{}

// hashOutput is the Output of the Hash node over input: all that comes from
// there.
func (reg *subPlanReg) hashOutput(input optimizer.Node, qualify bool) ([]string, bool) {
	n := optimizer.PrintedNode(input)
	if _, ok := reg.targetList(n, qualify); !ok {
		return nil, false
	}
	reg.names().parent[nodePtr(theHash)] = reg.names().parent[nodePtr(n)]
	list := reg.targets[n]
	if own, ok := reg.targets[optimizer.HashAbove{Node: n}]; ok {
		list = own
	}
	return reg.listText(list, theHash, qualify), true
}

// keyEntryText is a sort key, a column of the input: get_variable for OUTER_VAR.
func (reg *subPlanReg) keyEntryText(key optimizer.Expr, input optimizer.Node, qualify bool) (string, bool) {
	switch key.(type) {
	case *optimizer.ColumnRef, *optimizer.TableOidExpr, *optimizer.RowExpr:
	default:
		return "", false
	}
	if reg.names() == nil {
		return "", false
	}
	e, ok := optimizer.EntryOfExpr(key, input)
	if !ok {
		return "", false
	}
	return reg.entryText(e, theHash, qualify), true
}

// unnamedKeyText is keyEntryText for a column that prints as its bare name although
// the names of relations are shown: a column of a subquery that has no scan.
func (reg *subPlanReg) unnamedKeyText(key optimizer.Expr, input optimizer.Node, text string, qualify bool) (string, bool) {
	c, ok := key.(*optimizer.ColumnRef)
	if !ok || !qualify || text != pgQuoteIdent(c.Name) || input == nil || c.Index >= len(input.Output()) {
		return "", false
	}
	return reg.keyEntryText(key, input, qualify)
}

// computedKeyText is a key that goopg's Sort computes and PostgreSQL's input.
func (reg *subPlanReg) computedKeyText(key optimizer.Expr, input optimizer.Node, qualify bool) (string, bool) {
	if reg.names() == nil || reg.rowMerge || isConstExpr(key) {
		return "", false
	}
	known := true
	optimizer.WalkExprTree(key, func(x optimizer.Expr) {
		if c, ok := x.(*optimizer.ColumnRef); ok {
			_, found := optimizer.EntryOf(input, c.Index)
			known = known && found
		}
	})
	if !known {
		return "", false
	}
	at := optimizer.Node(theHash)
	if so, ok := optimizer.PrintedNode(input).(*optimizer.SetOp); ok {
		at = so // its members compute it
	}
	text := reg.exprText(key, input, at, qualify)
	if isPlaceHolder(key) {
		return text, true
	}
	return forceParen(text), true
}

func emitHashOutput(rows *[]Row, input optimizer.Node, indent int, opts parser.ExplainOptions, reg *subPlanReg) {
	if !opts.Verbose {
		return
	}
	if cols, ok := reg.hashOutput(input, reg.names().qualifyTlist()); ok && len(cols) > 0 {
		*rows = append(*rows, Row{NewStringDatum(strings.Repeat(" ", indent*2) + "Output: " + strings.Join(cols, ", "))})
	}
}

// entryText deparses an entry in the target list of the node at. What another
// node computes is in parentheses, as get_special_variable prints it, and its
// sublinks belong to that node.
func (reg *subPlanReg) entryText(e optimizer.OutputEntry, at optimizer.Node, qualify bool) string {
	if e.Column.Column != "" {
		text := reg.columnText(e.Column, qualify)
		if rel, ok := strings.CutSuffix(text, ".*"); ok && e.Column.Row == "" {
			below := false // an Append, whose members have the constant itself
			for up := at; up != nil; up = reg.names().parent[nodePtr(up)] {
				if so, ok := up.(*optimizer.SetOp); ok && up != at && setOpRendersAsAppend(so) {
					below = true
				}
				lr, ok := up.(*optimizer.LockRows)
				if t := treeOf(up); t != nil && (up != at || !t.Changes(e.Column)) {
					lr, ok = t.Locked(planChildren(up)[0]), true
				}
				if ok {
					leaves := optimizer.RecheckLeaves(at)
					_, isLock := at.(*optimizer.LockRows) // a leaf there
					return lr.RowText(e.Column, rel, !isLock && len(leaves) == 1 && (below || at != theHash && leaves[0] == at))
				}
			}
			return reg.rowText(e.Column, text, at)
		}
		return text
	}
	if c, ok := e.Expr.(*optimizer.CollateExpr); ok {
		// The RelabelType of a sort key with another collation. It is implicit:
		// only a reference to it shows it.
		operand := e
		operand.Expr = c.Operand
		if e.Home == at {
			return reg.computedText(operand, at, qualify)
		}
		text, typ := reg.computedText(operand, e.Home, qualify), "text"
		if t, ok := optimizer.ExprResultType(c.Operand); ok {
			mod := int64(0)
			if len(t.Args) > 0 {
				mod = t.Args[0]
			}
			if name, ok := castTypeName(t.Name, mod); ok {
				typ = name
			}
		}
		return "((" + text + ")::" + typ + ")"
	}
	if e.Type != nil && reg.constant != nil {
		if text, ok := reg.constant(e.Expr, *e.Type); ok {
			if e.Nullable && e.Home != at {
				return "(" + text + ")"
			}
			return text
		}
	}
	if c, ok := e.Expr.(*optimizer.CastExpr); ok && c.Typmod == 0 && isConstExpr(c.Operand) && !e.Nullable && reg.constant != nil {
		if t, ok := optimizer.ExprResultType(c); ok {
			if text, ok := reg.constant(c, t); ok {
				return text
			}
		}
	}
	if e.Remote && e.Expr != nil && !isConstExpr(e.Expr) {
		e.Expr = optimizer.FoldConstants(e.Expr) // no plan node has done it
	}
	_, typed := e.Expr.(*optimizer.TypedStringLit)
	if c, ok := e.Expr.(*optimizer.CastExpr); ok {
		_, typed = c.Operand.(*optimizer.StringConst)
	}
	if e.Expr != nil && (typed || isConstExpr(e.Expr)) && !e.Nullable {
		return formatKeyExprQual(e.Expr, reg, qualify)
	}
	if e.Home == at && !e.Remote || at == nil {
		if c, ok := e.Expr.(*optimizer.FuncCall); ok && c.Cast != nil && !c.Cast.Explicit {
			e.Expr = c.Args[0] // deparse_expression without showimplicit
		}
		return reg.computedText(e, at, qualify)
	}
	queued := len(reg.pending)
	known := make(map[optimizer.Node]bool, len(reg.planQueued))
	for p := range reg.planQueued {
		known[p] = true
	}
	if at = e.Home; e.Remote {
		at = nil
	}
	text := reg.computedText(e, at, qualify)
	for _, p := range reg.pending[queued:] {
		delete(reg.num, p.expr)
		if !known[p.plan] {
			delete(reg.planQueued, p.plan)
		}
	}
	reg.pending = reg.pending[:queued]
	return "(" + text + ")"
}

// constText is get_const_expr for a constant that is assigned to a column of
// type t, or false if e is not one.
func constText(ctx *Context, e optimizer.Expr, t catalog.Type) (string, bool) {
	if t.Name == "regclass" {
		return regclassText(ctx, e)
	}
	e = optimizer.FoldConstants(e)
	for x := e; !isConstExpr(x); {
		c, ok := x.(*optimizer.CastExpr)
		if !ok {
			return "", false
		}
		x = c.Operand
	}
	if lit, ok := e.(*optimizer.StringConst); ok && t.Name == "bytea" && !t.IsArray {
		e = optimizer.NewCastExpr(0, lit, t.Name, true) // byteain, not a text assigned to bytea
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return "", false
	}
	t = t.SplitArray()
	oid := columnTypeOID(im, &catalog.Table{}, t)
	typmod := int64(catalog.AttTypmodForOID(oid, t.Args))
	label := "::" + formatTypeWithTypmod(ctx, oid, typmod)
	if typmod < 0 {
		label = "::" + functionCatalog(ctx).FormatTypeWithTypemod(oid)
	}
	d, err := evalExpr(e, nil, ctx)
	if err == nil && !d.IsNull() {
		d, err = assignTo(ctx, &catalog.Column{Type: t}, d)
	}
	if err != nil {
		return "", false
	}
	if d.IsNull() {
		return "NULL" + label, true
	}
	v := OutputText(ctx, t, d)
	switch digit := v != "" && '0' <= v[0] && v[0] <= '9'; oid {
	case catalog.OIDBool:
		if v == "t" || v == "true" {
			return "true", true
		}
		return "false", true
	case catalog.OIDInt4:
		if digit {
			return v, true
		}
	case catalog.OIDNumeric:
		if digit && strings.ContainsAny(v, "eE.") {
			if typmod < 0 {
				label = ""
			}
			return v + label, true
		}
	}
	return quoteLiteral(v) + label, true
}

// assignTo gives a constant the type of a column with its length or precision.
func assignTo(ctx *Context, col *catalog.Column, d Datum) (Datum, error) {
	row := Row{d}
	if err := coerceRowForConstraintChecks([]catalog.Column{*col}, row, func(int) bool { return true }, ctx, 0); err != nil {
		return Datum{}, err
	}
	if d = row[0]; d.Kind == KindString && !col.Type.IsArray {
		s, err := coerceTextLikeDatum(col.Type, d)
		return NewStringDatum(s), err
	}
	return d, nil
}

// regclassText prints the sequence that is the argument of a call.
func regclassText(ctx *Context, e optimizer.Expr) (string, bool) {
	var oid uint32
	switch x := e.(type) {
	case *optimizer.IntegerConst:
		oid = uint32(x.Value)
	case *optimizer.StringConst:
		d, err := evalExpr(optimizer.NewCastExpr(0, x, "regclass", true), nil, ctx)
		if err != nil {
			return "", false // the call reports it
		}
		if d.Kind != KindInt {
			return "", false
		}
		oid = uint32(d.Int)
	default:
		return "", false
	}
	return quoteLiteral(regclassOIDToName(ctx, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), oid)) + "::regclass", true
}

func isConstExpr(e optimizer.Expr) bool {
	switch e.(type) {
	case *optimizer.IntegerConst, *optimizer.NumericConst, *optimizer.StringConst, *optimizer.BooleanConst, *optimizer.NullConst:
		return true
	}
	return false
}

// columnText names a column of a relation.
func (reg *subPlanReg) columnText(c optimizer.RelOutput, qualify bool) string {
	nm := reg.names()
	if c.Column == "*" && c.Row != "" {
		return explainIdent(c.Row) + ".*"
	}
	if sq, ok := c.Rel.(*optimizer.SubqueryScan); ok && c.Column == "*" && sq.IsAppendRelMember() {
		// adjust_appendrel_attrs makes a RowExpr of the row.
		cols := make([]string, len(sq.Output()))
		for i, col := range sq.Output() {
			cols[i] = pgQuoteIdent(sq.Alias) + "." + pgQuoteIdent(col.Name)
		}
		return "ROW(" + strings.Join(cols, ", ") + ")"
	}
	if c.Column == "*" {
		return relOutputNames([]optimizer.RelOutput{c}, nm)[0]
	}
	if r, ok := c.Rel.(*optimizer.Result); ok {
		// The relations that it stands for have no scan.
		for _, col := range r.Output() {
			if col.Name == c.Column {
				return nm.columnIn(r, col.SourceTableIdx, col.Name, qualify)
			}
		}
	}
	name := nm.shown(c.RTID, c.Column)
	if !strings.ContainsAny(name, "(*") {
		name = pgQuoteIdent(name)
	}
	if c.Row != "" {
		return explainIdent(c.Row) + "." + name
	}
	if !qualify {
		return name
	}
	if c.Rel == nil {
		if rel := nm.bySource[c.RTID]; rel != "" {
			return explainIdent(rel) + "." + name
		}
		return name
	}
	if rel, _, ok := strings.Cut(relOutputNames([]optimizer.RelOutput{c}, nm)[0], "."); ok {
		return rel + "." + name
	}
	return name
}

// rowText is text, the row c of a relation, in the list of the node at: above its
// scan the row of a partition is converted to the type of the partitioned table.
func (reg *subPlanReg) rowText(c optimizer.RelOutput, text string, at optimizer.Node) string {
	rel, ok := strings.CutSuffix(text, ".*")
	if !ok || c.Row != "" || ownsRow(at, c.RTID) {
		return text
	}
	return reg.convertedRow(rel)
}

// ownsRow says that the row of the relation rtid is no reference to a node below
// at: it is the relation that at scans or, in RETURNING, changes.
func ownsRow(at optimizer.Node, rtid int32) bool {
	if _, isScan := explainNodeRTID(at); isScan {
		return true
	}
	if so, ok := at.(*optimizer.SetOp); ok && setOpRendersAsAppend(so) {
		return true // its members compute it
	}
	t := treeOf(at)
	return t != nil && t.Changes(optimizer.RelOutput{RTID: rtid, Column: "*"})
}

// convertedRow is the row of the relation that the plan names rel, above its scan.
func (reg *subPlanReg) convertedRow(rel string) string {
	if _, parent := reg.rowParent(rel); parent != "" {
		return "((" + rel + ".*)::" + parent + ")"
	}
	return rel + ".*"
}

// rowParent is the partitioned table that the relation with the name rel is a
// partition of, or "", and the relation's number.
func (reg *subPlanReg) rowParent(rel string) (int32, string) {
	if reg.root == nil || reg.regText == nil {
		return 0, ""
	}
	if reg.partitionedRows == nil {
		reg.partitionedRows = optimizer.PartitionedRows(reg.root)
	}
	for id, oid := range reg.partitionedRows {
		if name := reg.names().bySource[id]; name != "" && explainIdent(name) == rel {
			return id, reg.regText("regclass", strconv.FormatUint(uint64(oid), 10))
		}
	}
	return 0, ""
}

// wholeRowText is the text of r in a condition or key, if it is the row of a
// relation.
func (reg *subPlanReg) wholeRowText(r *optimizer.RowExpr) (string, bool) {
	if reg == nil || reg.names() == nil || r.Constructor || r.Pulled || r.RowTypeOID == 0 || len(r.Elems) == 0 {
		return "", false
	}
	rel := ""
	for i, el := range r.Elems {
		c, ok := el.(*optimizer.ColumnRef)
		if !ok {
			return "", false
		}
		at, _, ok := strings.Cut(formatExprQual(c, reg, true), ".")
		if !ok || i > 0 && at != rel || strings.ContainsAny(at, "( ") && at[0] != '"' {
			return "", false
		}
		rel = at
	}
	if strings.HasPrefix(rel, `"*SELECT* `) {
		return "", false // adjust_appendrel_attrs makes a RowExpr of it
	}
	if id, _ := reg.rowParent(rel); ownsRow(reg.currentNode(), id) {
		return rel + ".*", true
	}
	return reg.convertedRow(rel), true
}

// computedText deparses what is computed at the node at, or elsewhere as a whole
// if at is nil.
func (reg *subPlanReg) computedText(e optimizer.OutputEntry, at optimizer.Node, qualify bool) string {
	defer reg.enter(e.Home)()
	expr := func(x optimizer.Expr, over optimizer.Node) string {
		return reg.exprText(x, over, at, qualify)
	}
	switch {
	case e.Agg != nil:
		i := e.Index - len(e.Agg.GroupExprs)
		if i >= len(e.Agg.Aggs) {
			call, ok := groupingMaskCall(e.Agg, e.Index)
			if !ok {
				return e.Agg.Output()[e.Index].Name
			}
			return expr(call, e.Agg.Child)
		}
		call, input := &e.Agg.Aggs[i], e.Agg.Input()
		if e.Agg.FinishesPartitions() {
			// Its arguments are those of the first partition's call.
			if first := partialAggregateBelow(e.Agg.Child); first != nil && i < len(first.Aggs) {
				call, input = &first.Aggs[i], first.Child
			}
		}
		if t, ok := optimizer.ExprResultType(call.Arg); ok && t.Name == "bytea" && strings.EqualFold(call.Name, "string_agg") && reg.constant != nil {
			// The delimiter is of the type of the values.
			if text, ok := reg.constant(call.Arg2, t); ok {
				plain := expr
				expr = func(x optimizer.Expr, over optimizer.Node) string {
					if x == call.Arg2 {
						return text
					}
					return plain(x, over)
				}
			}
		}
		if e.Remote {
			folded := *call
			folded.Arg, folded.Arg2 = optimizer.FoldConstants(call.Arg), optimizer.FoldConstants(call.Arg2)
			folded.ExtraArgs = make([]optimizer.Expr, len(call.ExtraArgs))
			for i, a := range call.ExtraArgs {
				folded.ExtraArgs[i] = optimizer.FoldConstants(a)
			}
			folded.Filter = optimizer.FoldConstants(call.Filter)
			call = &folded
		}
		return partialAggPrefix(e.Agg, e.Index) + reg.aggregateText(call, input, expr)
	case e.Window != nil:
		f := &e.Window.Funcs[e.Index]
		args := reg.argTexts(strings.ToLower(f.Name), f.Args, nil, func(a optimizer.Expr) string { return expr(a, e.Window.Child) })
		text := strings.ToLower(f.Name) + "(" + strings.Join(args, ", ") + ")"
		if f.Star {
			text = strings.ToLower(f.Name) + "(*)"
		}
		if f.Filter != nil {
			text += " FILTER (WHERE " + expr(f.Filter, e.Window.Child) + ")"
		}
		return text + " OVER " + pgQuoteIdent(e.Window.Name)
	}
	return expr(e.Expr, e.Over)
}

// exprText deparses x, an expression over the rows of over, at the node at.
func (reg *subPlanReg) exprText(x optimizer.Expr, over, at optimizer.Node, qualify bool) string {
	if over == nil {
		return formatKeyExprQual(x, reg, qualify)
	}
	// The columns print as what they are, and the sublinks of x are not copied,
	// since their numbers go by the expression.
	if reg.boundaryKeyName == nil {
		reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
	}
	optimizer.WalkExprTree(x, func(sub optimizer.Expr) {
		if r, ok := sub.(*optimizer.RowExpr); ok {
			if c, ok := optimizer.WholeRow(r, over); ok {
				if reg.rowNames == nil {
					reg.rowNames = map[*optimizer.RowExpr]string{}
				}
				reg.rowNames[r] = reg.rowText(c, reg.columnText(c, qualify), at)
			}
			return
		}
		if c, ok := optimizer.TargetColumn(over, sub); ok {
			if reg.targetText == nil {
				reg.targetText = map[optimizer.Expr]string{}
			}
			reg.targetText[sub] = reg.rowText(c, reg.columnText(c, qualify), at)
			return
		}
		c, ok := sub.(*optimizer.ColumnRef)
		if !ok {
			return
		}
		e, ok := optimizer.EntryOf(over, c.Index)
		if !ok {
			return
		}
		reg.boundaryKeyName[c] = reg.entryText(e, at, qualify)
	})
	out := formatKeyExprQual(x, reg, qualify)
	optimizer.WalkExprTree(x, func(sub optimizer.Expr) {
		switch c := sub.(type) {
		case *optimizer.ColumnRef:
			delete(reg.boundaryKeyName, c)
		case *optimizer.RowExpr:
			delete(reg.rowNames, c)
		}
	})
	return out
}

// aggregateText is get_agg_expr.
func (reg *subPlanReg) aggregateText(call *optimizer.AggregateCall, over optimizer.Node, expr func(optimizer.Expr, optimizer.Node) string) string {
	var given, keys []optimizer.Expr
	for i, a := range append([]optimizer.Expr{call.Arg, call.Arg2}, call.ExtraArgs...) {
		if a != nil && (i != 1 || !call.WithinGroup || call.UserAgg != nil) { // else it is the first of ExtraArgs
			given = append(given, a)
		}
	}
	for _, k := range call.WithinGroupOrderBy {
		keys = append(keys, optimizer.SortOperand(k.Expr))
	}
	name := strings.ToLower(call.Name)
	if call.UserAgg != nil {
		name = ""
	}
	args := reg.argTexts(name, given, keys, func(x optimizer.Expr) string { return expr(x, over) })
	args, keyTexts := args[:len(given)], args[len(given):]
	if n := len(args); call.ExplicitArray && n > 0 {
		args[n-1] = "VARIADIC " + args[n-1]
	}
	order := func(keys []optimizer.SortKey, texts []string) string {
		list := make([]string, len(keys))
		for i, k := range keys {
			if texts == nil {
				list[i] = expr(k.Expr, over)
			} else {
				list[i] = texts[i]
			}
			list[i] += sortClauseSuffix(k)
		}
		return "ORDER BY " + strings.Join(list, ", ")
	}
	text := call.Name + "("
	if call.Distinct {
		text += "DISTINCT "
	}
	if call.Star {
		text += "*"
	}
	text += strings.Join(args, ", ")
	if len(call.OrderBy) > 0 {
		text += " " + order(call.OrderBy, nil)
	}
	text += ")"
	if call.WithinGroup {
		text += " WITHIN GROUP (" + order(call.WithinGroupOrderBy, keyTexts) + ")"
	}
	if call.Filter != nil {
		text += " FILTER (WHERE " + expr(call.Filter, over) + ")"
	}
	return text
}

// sortClauseSuffix is the end of get_rule_orderby, which unlike a Sort Key says where
// the nulls go for each operator of a user.
func sortClauseSuffix(k optimizer.SortKey) string {
	s := sortOrderSuffix(k)
	if _, ok := k.Expr.(*optimizer.SortUsing); ok && !strings.Contains(s, " NULLS ") {
		if k.NullsFirst {
			return s + " NULLS FIRST"
		}
		return s + " NULLS LAST"
	}
	return s
}

// computedInJoin is the text of a column of the rows that a join compares, if a
// subquery below computes it.
func (reg *subPlanReg) computedInJoin(join optimizer.Node, i int) (string, bool) {
	j, ok := join.(*optimizer.Join)
	if !ok || j.Left == nil || j.Right == nil || i < 0 {
		return "", false
	}
	side := j.Left
	if n := len(j.Left.Output()); i >= n {
		side, i = j.Right, i-n
	}
	e, ok := optimizer.EntryOf(side, i)
	if !ok || e.Expr == nil {
		return "", false
	}
	return reg.entryText(e, theHash, true), true
}

func (reg *subPlanReg) findTargets() {
	if reg.targets == nil {
		reg.targets = optimizer.PlanTargets(reg.root)
	}
}

// appendResult prints the Result that PostgreSQL has above the Append or Sort n and
// returns the node line's indent for n and what is to be done after n. subtrees
// prints the subplans of the Result.
func (reg *subPlanReg) appendResult(n optimizer.Node, indent int, rows *[]Row, opts parser.ExplainOptions, s *nodeStats, subtrees func(indent, detail int)) (int, func()) {
	so := n
	switch n.(type) {
	case *optimizer.SetOp, *optimizer.Sort:
	default:
		return indent, func() {}
	}
	if reg.names() == nil || reg.root == nil || reg.resultShown[so] {
		return indent, func() {}
	}
	reg.findTargets()
	list, ok := reg.targets[optimizer.ResultAbove{Node: so}]
	if !ok {
		return indent, func() {}
	}
	reg.noteAppendResult(so)
	line, detail := "Result", 1
	showCosts := !opts.Set.Costs || opts.Costs
	if indent > 0 {
		detail = emitHashNodeLine(rows, line, indent, n, showCosts, s)
	} else {
		var first []Row
		emitHashNodeLine(&first, line, 0, n, showCosts, s)
		*rows = append(*rows, Row{NewStringDatum(strings.TrimPrefix(first[0][0].StringValue(), "->  "))})
	}
	if opts.Verbose && len(list) > 0 {
		*rows = append(*rows, Row{NewStringDatum(strings.Repeat(" ", detail*2) + "Output: " + strings.Join(reg.listText(list, n, reg.names().qualifyTlist()), ", "))})
	}
	appendUsageLines(rows, strings.Repeat(" ", detail*2), opts, reg.takeUsage(s))
	reg.takePassed(n)
	leave := reg.enterSublinks(n)
	deferred := reg.deferSubPlans()
	subtrees(indent, detail)
	leave()
	return detail, func() {
		if len(deferred) > 0 {
			defer reg.enterSublinks(n)()
			reg.requeueSubPlans(deferred)
			subtrees(indent, detail)
		}
	}
}

// hasResult says that n is an Append or a Sort with a Result above it, which is not in the plan.
func (reg *subPlanReg) hasResult(n optimizer.Node) bool {
	so := optimizer.PrintedNode(n)
	if reg.names() == nil || reg.root == nil {
		return false
	}
	reg.findTargets()
	_, ok := reg.targets[optimizer.ResultAbove{Node: so}]
	return ok
}

func (reg *subPlanReg) noteAppendResult(so optimizer.Node) {
	if reg.resultShown == nil {
		reg.resultShown = map[optimizer.Node]bool{}
	}
	reg.resultShown[so] = true
}

// nameComputed lets the columns of e, a condition over the rows of left and right,
// print as what the inputs compute, until the returned function is called.
func (reg *subPlanReg) nameComputed(e optimizer.Expr, left, right optimizer.Node, qualify bool) func() {
	if reg.names() == nil || left == nil || right == nil {
		return func() {}
	}
	var set []*optimizer.ColumnRef
	optimizer.WalkExprTree(e, func(x optimizer.Expr) {
		c, ok := x.(*optimizer.ColumnRef)
		if !ok {
			return
		}
		from, at := left, c.Index
		if w := len(left.Output()); at >= w {
			from, at = right, at-w
		}
		entry, ok := optimizer.EntryOf(from, at)
		if !ok || entry.Column.Column != "" || reg.boundaryKeyName[c] != "" {
			return
		}
		if reg.boundaryKeyName == nil {
			reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
		}
		reg.boundaryKeyName[c] = reg.entryText(entry, theHash, qualify)
		set = append(set, c)
	})
	return func() {
		for _, c := range set {
			delete(reg.boundaryKeyName, c)
		}
	}
}

// nameSortMembers replaces the texts of the keys of n for which PostgreSQL names
// another member of the equivalence class.
func (reg *subPlanReg) nameSortMembers(n optimizer.Node, keys []optimizer.SortKey, full, bare []string, qualify bool) {
	if reg.names() == nil || reg.root == nil {
		return
	}
	reg.findTargets()
	for i, e := range reg.targets[optimizer.SortMembers{Node: n}] {
		if e == (optimizer.OutputEntry{}) {
			continue
		}
		text := reg.entryText(e, n, qualify)
		if full[i] = text + sortOrderSuffix(keys[i]); bare != nil {
			bare[i] = text
		}
	}
}
