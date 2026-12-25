package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// EvalPlanQual for LockRows. The plan below it is computed again for one row of
// each table: the new version of a locked row that was updated concurrently, and
// for the others the row they had. PostgreSQL runs the plan with test tuples in
// place of its scans. Here nothing is scanned either, so that every node has at
// most one row and is a function of those of its inputs.

type rowRecheck struct {
	ctx *Context
	// outer is the row of the lateral join whose inner side is computed.
	outer Row
	// rows are the rows of the scans. A table that an outer join found no row of
	// has none, nor has a member of an Append that the row is not from.
	rows map[recheckRow]Row
	// copies are those of the relations of a foreign join while its local plan
	// is computed, by range table index.
	copies map[int32]Row
	// tids are the ctids of rows, and tid is that of the row computed last, or
	// nil if that is not a row of one table.
	tids map[recheckRow]storage.ItemPointer
	tid  *storage.ItemPointer
}

// recheckRow is the name of a scan's junk column, and the OID of the scan's
// table, as the members of an Append share the name.
type recheckRow struct {
	mark  string
	table uint32
}

// newRowRecheck finds the rows that make up a row of the plan n. newest has the
// locked rows that have another version now.
func newRowRecheck(ctx *Context, n optimizer.Node, row Row, newest map[string]storage.ItemPointer) (*rowRecheck, error) {
	r := &rowRecheck{ctx: ctx, rows: map[recheckRow]Row{}, tids: map[recheckRow]storage.ItemPointer{}}
	marks := map[string]Datum{}
	for i, c := range n.Output() {
		if c.Resjunk && i < len(row) {
			marks[c.Name] = row[i]
		}
	}
	for _, leaf := range optimizer.RecheckLeaves(n) {
		if fs, ok := leaf.(*optimizer.ForeignScan); ok {
			if target, _ := fs.Identified(); target {
				continue // the version is of a local member
			}
			rels := fs.RowCopies()
			if fs.Rels == nil {
				rels = fs.BaseRels()
			}
			for i, c := range fs.Output()[len(fs.Output())-len(rels):] {
				d := marks[c.Name]
				if d.IsNull() {
					continue
				}
				copied, err := foreignRowOf(ctx, rels[i].Table.Columns, d.StringValue())
				if err != nil {
					return nil, err
				}
				r.rows[recheckRow{mark: c.Name}] = copied
			}
			continue
		}
		if p, ok := leaf.(*optimizer.Project); ok {
			// Its columns follow one that is null if there was no row.
			schema, n := p.Output(), p.RowCopyWidth()
			if marks[schema[n].Name].IsNull() {
				continue
			}
			copied := make(Row, n)
			for i := range copied {
				copied[i] = marks[schema[n+1+i].Name]
			}
			r.rows[recheckRow{mark: schema[n].Name}] = copied
			continue
		}
		name, tbl := optimizer.RowMarkColumn(leaf.Output()), optimizer.ScanTable(leaf)
		if at := optimizer.TableoidMark(n.Output(), name); at >= 0 && (row[at].IsNull() || uint32(row[at].Int) != tbl.OID) {
			continue
		}
		tid, ok := newest[name]
		if !ok {
			if tid, ok = parseRowCTID(marks[name]); !ok {
				continue
			}
		}
		stored, err := fetchHeapRow(ctx, tbl, tid)
		if err != nil {
			return nil, err
		}
		if stored == nil {
			return nil, &ExecError{Code: "XX000", Message: "failed to fetch tuple for EvalPlanQual recheck"}
		}
		key := recheckRow{name, tbl.OID}
		r.rows[key], r.tids[key] = stored, tid
	}
	return r, nil
}

// fetchHeapRow reads the tuple at tid, whatever its visibility; nil if there is
// none.
func fetchHeapRow(ctx *Context, tbl *catalog.Table, tid storage.ItemPointer) (Row, error) {
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: ctx.Catalog.RelFileNode(tbl), Block: tid.Block})
	if err != nil {
		return nil, err
	}
	defer ctx.Pool.Unpin(slot)
	slot.RLock()
	defer slot.RUnlock()
	tup, err := storage.PageGetHeapTuple(slot.Page(), tid.Offset)
	if err != nil {
		return nil, nil
	}
	row, err := wholeHeapRow(ctx, ctx.Catalog.RelFileNode(tbl), tbl.Columns, tup)
	if err != nil {
		return nil, err
	}
	return cloneRowOwned(row), nil
}

// foreignRowText is the copy of a foreign row that a junk column carries, in the
// form in which a server sends ROW(...).
func foreignRowText(ctx *Context, cols []catalog.Column, row Row) (string, error) {
	var kept []catalog.Column
	var out Row
	for i, c := range cols {
		if c.Dropped {
			continue
		}
		d := NullDatum
		if !row[i].IsNull() {
			s, err := ForeignOutput(ctx, c.Type, row[i])
			if err != nil {
				return "", err
			}
			d = NewStringDatum(s)
		}
		c.Type = catalog.Type{Name: "text"} // already written
		kept, out = append(kept, c), append(out, d)
	}
	return rowToCompositeText(ctx, kept, out), nil
}

func foreignRowOf(ctx *Context, cols []catalog.Column, text string) (Row, error) {
	fields, nulls, err := parseRecordText(text)
	if err != nil {
		return nil, err
	}
	in, row, next := NewForeignInput(ctx, cols), make(Row, len(cols)), 0
	for i, c := range cols {
		if c.Dropped {
			continue
		}
		if next >= len(fields) {
			return nil, &ExecError{Code: "XX000", Message: "the copy of a foreign row has too few columns"}
		}
		if !nulls[next] {
			if row[i], err = in.Value(i, []byte(fields[next])); err != nil {
				return nil, err
			}
		}
		next++
	}
	return row, nil
}

func (r *rowRecheck) project(child optimizer.Node, targets []optimizer.Expr) (Row, bool, error) {
	in, ok, err := r.row(child)
	if !ok || err != nil {
		return nil, false, err
	}
	out := make(Row, len(targets))
	for i, t := range targets {
		if out[i], err = r.eval(t, in); err != nil {
			return nil, false, err
		}
	}
	return out, true, nil
}

// row computes the row of n. ok is false if it has none.
func (r *rowRecheck) row(n optimizer.Node) (row Row, ok bool, err error) {
	switch x := n.(type) {
	case *optimizer.Project:
		if n := x.RowCopyWidth(); n >= 0 {
			r.tid = nil
			row, ok := r.rows[recheckRow{mark: x.Output()[n].Name}]
			return concatRows(row, nullRow(len(x.Output())-n)), ok, nil
		}
		return r.project(x.Child, x.Targets)
	case *optimizer.Result: // the one-time filter held already
		return r.project(x.Child, x.Targets)
	case *optimizer.ProjectSet:
		in, ok, err := r.row(x.Child)
		if !ok || err != nil {
			return nil, false, err
		}
		r.tid = nil
		return r.firstOf(newProjectSetOp(x, &rowsOp{rows: []Row{in}, schema: x.Child.Output()}))
	case *optimizer.SetOp:
		for _, m := range optimizer.AppendMembers(x) {
			if row, ok, err = r.row(m); ok || err != nil {
				return row, ok, err
			}
		}
		return nil, false, nil
	case *optimizer.Filter:
		in, ok, err := r.row(x.Child)
		if !ok || err != nil {
			return nil, false, err
		}
		ok, err = r.holds(x.Predicate, in)
		return in, ok, err
	case *optimizer.Sort:
		return r.row(x.Child)
	case *optimizer.IncrementalSort:
		return r.row(x.Child)
	case *optimizer.Limit:
		return r.row(x.Child) // the row was counted already
	case *optimizer.Materialize:
		return r.row(x.Child)
	case *optimizer.Memoize:
		return r.row(x.Child)
	case *optimizer.Join:
		return r.join(x)
	case *optimizer.NestedLoopIndexJoin:
		outer, ok, err := r.row(x.Outer)
		if !ok || err != nil || x.Type == optimizer.JoinTypeAnti {
			return outer, ok && err == nil, err
		}
		if x.NoMatch {
			return concatRows(outer, nullRow(len(x.Inner.Output()))), true, nil
		}
		marks := x.InnerMarks()
		if x.Type == optimizer.JoinTypeSemi && len(marks) == 0 {
			_, ok, err = r.probe(x, outer)
			return outer, ok, err
		}
		var inner Row
		switch scan := x.Inner.(type) {
		case *optimizer.IndexScan:
			inner, ok, err = r.indexScan(scan, outer)
		case *optimizer.BitmapHeapScan:
			inner, ok, err = r.bitmapScan(scan, outer)
		}
		r.tid = nil
		if err != nil {
			return nil, false, err
		}
		if ok {
			merged := concatRows(outer, inner)
			if ok, err = r.holds(x.Predicate, merged); ok || err != nil {
				if x.Type == optimizer.JoinTypeSemi {
					return concatRows(outer, nullRow(len(marks))), ok, err
				}
				return merged, ok, err
			}
		}
		if x.Type != optimizer.JoinTypeLeft {
			return nil, false, nil
		}
		return concatRows(outer, nullRow(len(x.Inner.Output()))), true, nil
	case *optimizer.SeqScan:
		row, ok := r.leaf(x.Table, x.Output())
		return row, ok, nil
	case *optimizer.IndexScan:
		return r.indexScan(x, nil)
	case *optimizer.BitmapHeapScan:
		return r.bitmapScan(x, nil)
	case *optimizer.TidScan:
		row, ok := r.leaf(x.Table, x.Output())
		if !ok || x.CurrentOf != "" { // TidRecheck
			return row, ok, nil
		}
		ok, err := r.holds(x.TidQual(), row)
		return row, ok, err
	case *optimizer.ForeignScan:
		return r.foreignScan(x)
	}
	return nil, false, &ExecError{Code: "XX000", Message: fmt.Sprintf("%T cannot be computed again for a locked row", n)}
}

// eval computes an expression over the row computed last, whose ctid it can have.
func (r *rowRecheck) eval(e optimizer.Expr, row Row) (Datum, error) {
	if r.tid == nil {
		return evalExpr(e, row, r.ctx)
	}
	return evalExprSlot(e, &MaterializedSlot{row: row, ctidBlock: uint32(r.tid.Block), ctidOff: r.tid.Offset, hasCTID: true}, r.ctx)
}

// holds is ExecQual.
func (r *rowRecheck) holds(e optimizer.Expr, row Row) (bool, error) {
	if e == nil {
		return true, nil
	}
	d, err := r.eval(e, row)
	return err == nil && !d.IsNull() && d.BoolValue(), err
}

// leaf is the row of a scan of a table. The junk column is not needed again.
func (r *rowRecheck) leaf(tbl *catalog.Table, schema optimizer.Schema) (Row, bool) {
	key := recheckRow{mark: optimizer.RowMarkColumn(schema)}
	if tbl != nil {
		key.table = tbl.OID
	}
	row, ok := r.rows[key]
	r.tid = nil
	if !ok {
		return nil, false
	}
	if tid, ok := r.tids[key]; ok {
		r.tid = &tid
	}
	return concatRows(row, nullRow(len(schema)-len(row))), true
}

// bitmapScan checks the conditions of a bitmap scan. Those of the index are over
// the joined row if outer is one.
func (r *rowRecheck) bitmapScan(x *optimizer.BitmapHeapScan, outer Row) (Row, bool, error) {
	row, ok := r.leaf(x.Table, x.Output())
	if !ok {
		return nil, false, nil
	}
	ok, err := r.holds(x.Cond, row)
	joined := row
	if outer != nil {
		joined = concatRows(outer, row)
	}
	for i := 0; i < len(x.BitmapQual) && ok && err == nil; i++ {
		ok, err = r.holds(x.BitmapQual[i], joined)
	}
	return row, ok, err
}

// probe runs a join by index probes for one outer row.
func (r *rowRecheck) probe(x *optimizer.NestedLoopIndexJoin, outer Row) (Row, bool, error) {
	op, err := Build(x)
	if err != nil {
		return nil, false, err
	}
	join, ok := op.(*nestedLoopIndexJoinOp)
	if !ok {
		return nil, false, &ExecError{Code: "XX000", Message: fmt.Sprintf("unexpected operator %T of a nested loop", op)}
	}
	join.outer = &rowsOp{rows: []Row{outer}, schema: x.Outer.Output()}
	return r.firstOf(join)
}

// indexScan checks the conditions of an index scan, whose keys can be columns of
// the row outer.
func (r *rowRecheck) indexScan(x *optimizer.IndexScan, outer Row) (Row, bool, error) {
	row, ok := r.leaf(x.Table, x.Output())
	if !ok {
		return nil, false, nil
	}
	if ok, err := r.nullTests(x, row); !ok || err != nil {
		return nil, false, err
	}
	if ok, err := r.holds(x.Cond, row); !ok || err != nil {
		return nil, false, err
	}
	scan, cloned := *x, true
	if outer != nil {
		key := func(e optimizer.Expr) optimizer.Expr {
			if e == nil {
				return nil
			}
			out, ok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
				cp := *c
				cp.Index += len(row)
				return &cp
			})
			cloned = cloned && ok
			return out
		}
		keys := func(list []optimizer.Expr) []optimizer.Expr {
			out := make([]optimizer.Expr, len(list))
			for i, e := range list {
				out[i] = key(e)
			}
			return out
		}
		scan.Key, scan.LowKey, scan.HighKey = key(x.Key), key(x.LowKey), key(x.HighKey)
		scan.Keys, scan.SAOPKeys, scan.RangePrefix = keys(x.Keys), keys(x.SAOPKeys), keys(x.RangePrefix)
		scan.SAOPColQuals = append([]optimizer.SAOPColQual(nil), x.SAOPColQuals...)
		for i := range scan.SAOPColQuals {
			q := &scan.SAOPColQuals[i]
			q.Key = key(q.Key)
			if q.Array != nil {
				q.Array = keys(q.Array)
			}
		}
	}
	bounded := x.Key != nil || len(x.Keys)+len(x.SAOPKeys) > 0 || x.LowKey != nil || x.HighKey != nil
	cond := indexScanPredicate(&scan)
	if !cloned || bounded && cond == nil {
		return nil, false, &ExecError{Code: "XX000", Message: fmt.Sprintf("the condition of index \"%s\" cannot be checked again", x.Index.Name)}
	}
	ok, err := r.holds(cond, concatRows(row, outer))
	return row, ok, err
}

// nullTests checks the IS [NOT] NULL conditions of an index scan.
func (r *rowRecheck) nullTests(x *optimizer.IndexScan, row Row) (bool, error) {
	kinds := []optimizer.IndexNullTest{x.LeadingNullTest}
	for _, t := range x.ExtraNullTests {
		kinds = append(kinds, t.Kind)
	}
	for _, k := range kinds {
		if k == optimizer.IndexNullTestNone {
			continue
		}
		ref, ok := indexScanColumnRef(x, x.Index.Columns[len(x.RangePrefix)])
		if !ok {
			return false, &ExecError{Code: "XX000", Message: fmt.Sprintf("the condition of index \"%s\" cannot be checked again", x.Index.Name)}
		}
		d, err := r.eval(ref, row)
		if err != nil || d.IsNull() != (k == optimizer.IndexNullTestIsNull) {
			return false, err
		}
	}
	return true, nil
}

// firstOf is the first row of an operator.
func (r *rowRecheck) firstOf(op Operator) (row Row, ok bool, err error) {
	defer func() {
		if cerr := op.Close(); err == nil {
			err = cerr
		}
	}()
	if err := op.Open(r.ctx); err != nil {
		return nil, false, err
	}
	slot, err := op.Next()
	if err == EOF {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return cloneRowOwned(slot.Materialize().Row()), true, nil
}

func (r *rowRecheck) foreignScan(x *optimizer.ForeignScan) (Row, bool, error) {
	schema := x.Output()
	if x.Rels != nil {
		// postgresRecheckForeignScan
		local, cols := x.LocalJoin()
		in := &rowRecheck{ctx: r.ctx, rows: r.rows, copies: map[int32]Row{}}
		for i, rel := range x.RowCopies() {
			if row, ok := r.rows[recheckRow{mark: schema[len(cols)+i].Name}]; ok {
				in.copies[rel.RTID] = row
			}
		}
		joined, ok, err := in.row(local)
		r.tid = nil
		if !ok || err != nil {
			return nil, false, err
		}
		out := nullRow(len(schema))
		for i, from := range cols {
			if from >= 0 {
				out[i] = joined[from]
			}
		}
		return out, true, nil
	}
	row, ok := r.leaf(nil, schema)
	if !x.Marked() {
		row, ok = r.copies[x.RTID]
		row = append(Row(nil), row...)
	}
	if !ok {
		return nil, false, nil
	}
	if x.TableoidColumn {
		// The copy has the table's columns only.
		n := len(x.Table.Columns)
		row = append(row, nullRow(max(0, n+1-len(row)))...)
		row[n] = Datum{Kind: KindInt, Int: int64(x.Table.OID)}
	}
	if err := computeVirtual(r.ctx, x.Virtual, row); err != nil {
		return nil, false, err
	}
	for _, q := range x.RecheckQuals() {
		if ok, err := r.holds(q, row); !ok || err != nil {
			return nil, false, err
		}
	}
	return row, true, nil
}

// join computes a join. The keys of a hash or merge join are a part of its
// predicate. An anti join is not checked again: PostgreSQL takes the inner row
// that the joined row had, and that is none.
func (r *rowRecheck) join(x *optimizer.Join) (Row, bool, error) {
	if x.NoMatch {
		if x.Type == optimizer.JoinTypeRight {
			right, ok, err := r.row(x.Right)
			return concatRows(nullRow(len(x.Left.Output())), right), ok, err
		}
		left, ok, err := r.row(x.Left)
		return concatRows(left, nullRow(len(x.Right.Output()))), ok, err
	}
	if x.Type.IsRightSemiAnti() {
		right, ok, err := r.row(x.Right)
		if !ok || err != nil {
			return nil, false, err
		}
		if x.Type == optimizer.JoinTypeRightAnti {
			return right, true, nil
		}
		tid := r.tid
		r.tid = nil
		if marks := x.InnerMarks(); len(marks) > 0 {
			left, ok, err := r.row(x.Left)
			if r.tid = nil; ok && err == nil {
				ok, err = r.holds(x.Predicate, concatRows(left, right))
			}
			r.tid = tid
			return concatRows(right, nullRow(len(marks))), ok, err
		}
		found, err := r.anyMatch(x.Left, x.Predicate, func(inner Row) Row { return concatRows(inner, right) })
		r.tid = tid
		return right, found, err
	}
	if x.Type == optimizer.JoinTypeInner && !x.Lateral && optimizer.ReadsUnionAgain(x.Left, false) {
		right, ok, err := r.row(x.Right)
		r.tid = nil
		if !ok || err != nil {
			return nil, false, err
		}
		return r.firstMatch(x.Left, x.Predicate, func(left Row) Row { return concatRows(left, right) })
	}
	left, hasLeft, err := r.row(x.Left)
	if err != nil {
		return nil, false, err
	}
	leftTid := r.tid
	r.tid = nil
	keepLeft := x.Type == optimizer.JoinTypeLeft || x.Type == optimizer.JoinTypeFull
	keepRight := x.Type == optimizer.JoinTypeRight || x.Type == optimizer.JoinTypeFull
	if !hasLeft && !keepRight {
		return nil, false, nil
	}
	if x.Type == optimizer.JoinTypeAnti {
		ok := true
		if x.NullAware {
			// PostgreSQL has a subplan in a condition for NOT IN.
			ok, err = r.notIn(x, left)
		}
		r.tid = leftTid
		return left, ok, err
	}
	if x.Lateral {
		defer r.bind(left)()
	}
	if marks := x.InnerMarks(); len(marks) > 0 {
		right, ok, err := r.row(x.Right)
		if r.tid = nil; ok && err == nil {
			ok, err = r.holds(x.Predicate, concatRows(left, right))
		}
		r.tid = leftTid
		return concatRows(left, nullRow(len(marks))), ok, err
	}
	if x.Type == optimizer.JoinTypeSemi {
		found, err := r.anyMatch(x.Right, x.Predicate, func(inner Row) Row { return concatRows(left, inner) })
		r.tid = leftTid
		return left, found, err
	}
	if hasLeft && optimizer.ReadsUnionAgain(x.Right, x.Lateral) {
		merged, ok, err := r.firstMatch(x.Right, x.Predicate, func(right Row) Row { return concatRows(left, right) })
		if !ok && keepLeft {
			merged = concatRows(left, nullRow(len(x.Right.Output())))
		}
		return merged, (ok || keepLeft) && err == nil, err
	}
	right, hasRight, err := r.row(x.Right)
	r.tid = nil
	if err != nil {
		return nil, false, err
	}
	if hasLeft && hasRight {
		merged := concatRows(left, right)
		if ok, err := r.holds(x.Predicate, merged); ok || err != nil {
			return merged, ok, err
		}
	}
	switch {
	case hasLeft && keepLeft:
		return concatRows(left, nullRow(len(x.Right.Output()))), true, nil
	case hasRight && keepRight:
		return concatRows(nullRow(len(x.Left.Output())), right), true, nil
	}
	return nil, false, nil
}

// bind makes row the outer row of the expressions below a lateral join until the
// function it returns is called (lateralJoinStream.bindOuter).
func (r *rowRecheck) bind(row Row) func() {
	saved, outer := r.ctx.CTERowCache, r.outer
	r.ctx.CTERowCache, r.outer = nil, row
	r.ctx.OuterRows = append(r.ctx.OuterRows, row)
	return func() {
		r.outer = outer
		r.ctx.OuterRows = r.ctx.OuterRows[:len(r.ctx.OuterRows)-1]
		r.ctx.CTERowCache = saved
	}
}

// notIn says whether the condition of a join for NOT IN is false for all rows of
// its right side, and not null.
func (r *rowRecheck) notIn(x *optimizer.Join, left Row) (bool, error) {
	found, err := r.anyRow(x.Right, func(inner Row) (bool, error) {
		d, err := r.eval(x.Predicate, concatRows(left, inner))
		return err == nil && (d.IsNull() || d.BoolValue()), err
	})
	return !found, err
}

// anyMatch runs the inner side of a semi join that has no marks: its tables are
// read as the statement sees them.
func (r *rowRecheck) anyMatch(inner optimizer.Node, cond optimizer.Expr, merge func(Row) Row) (bool, error) {
	return r.anyRow(inner, func(row Row) (bool, error) { return r.holds(cond, merge(row)) })
}

// firstMatch is the first joined row with a row of one side, which is read again.
func (r *rowRecheck) firstMatch(side optimizer.Node, cond optimizer.Expr, merge func(Row) Row) (joined Row, ok bool, err error) {
	ok, err = r.anyRow(side, func(row Row) (bool, error) {
		joined = merge(row)
		return r.holds(cond, joined)
	})
	return joined, ok && err == nil, err
}

func (r *rowRecheck) anyRow(inner optimizer.Node, cond func(Row) (bool, error)) (found bool, err error) {
	op, err := Build(inner)
	if err != nil {
		return false, err
	}
	defer func() {
		if cerr := op.Close(); err == nil {
			err = cerr
		}
	}()
	if b, ok := asLateralBindable(op); ok && r.outer != nil {
		b.BindLateralOuter(&MaterializedSlot{row: r.outer})
	}
	if err := op.Open(r.ctx); err != nil {
		return false, err
	}
	for {
		slot, err := op.Next()
		if err == EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if ok, err := cond(slot.Materialize().Row()); ok || err != nil {
			return ok, err
		}
	}
}

// rowCopyOp is the projection that copies the rows of a function in FROM to junk
// columns. The function can read the outer row of a lateral join.
type rowCopyOp struct {
	*projectOp
	from lateralBindable
}

func (o rowCopyOp) BindLateralOuter(slot SlotView) { o.from.BindLateralOuter(slot) }
