package executor

import (
	"maps"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// keepTypeStatistics follows a change of the type oid in the statistics of the columns
// whose values are of it or have such values in them. In memory these are texts, which
// say something else after the change. Call the result when it is made.
func (o *ddlOp) keepTypeStatistics(oid uint32) (follow func()) {
	ctx := o.ctx
	im := ctx.inMemory()
	if im == nil {
		return func() {}
	}
	type stored struct {
		tbl  *catalog.Table
		inh  bool
		col  int
		vals [][]byte // the most common ones, then the histogram
	}
	var kept []stored
	contents := newTypeContents(ctx)
	add := func(t *catalog.Table) {
		if t == nil || t.Stats == nil {
			return
		}
		columns := t.Columns // another session may drop one meanwhile
		for i := range columns {
			c := &columns[i]
			if c.Type.Class == 0 || c.Dropped || !contents.contains(contents.columnType(t, *c), oid) {
				continue
			}
			for _, inh := range []bool{false, true} {
				cs := columnStatsAt(t.Stats, inh, i)
				if cs == nil || len(cs.MCV)+len(cs.Histogram) == 0 {
					continue
				}
				s := stored{tbl: t, inh: inh, col: i}
				for _, text := range statTexts(cs) {
					v, err := encodeValuePGCtx(c.Type, statDatum(im, t, c, *text), ctx, 0)
					s.vals = append(s.vals, v)
					if err != nil {
						s.vals = nil
						break
					}
				}
				kept = append(kept, s)
			}
		}
	}
	for _, t := range im.UserRelations(contents.db) {
		add(t)
		for _, idx := range im.IndexesToRead(t, contents.db) {
			add(idx.KeyRelation)
		}
	}
	return func() {
		forgetEnums(ctx)
		for _, s := range kept {
			old := s.tbl.Stats
			st := *old
			st.Columns, st.InhColumns = slices.Clone(old.Columns), slices.Clone(old.InhColumns)
			cs := columnStatsAt(&st, s.inh, s.col)
			cs.MCV, cs.Histogram = slices.Clone(cs.MCV), slices.Clone(cs.Histogram)
			texts := statTexts(cs)
			known := len(s.vals) == len(texts)
			for i := 0; known && i < len(texts); i++ {
				d, err := ctx.decodeValue(s.tbl.Columns[s.col].Type, s.vals[i], array.DefaultOutputStyle())
				if known = err == nil; known {
					*texts[i] = d.Format()
				}
			}
			if !known {
				cs.MCV, cs.Histogram = nil, nil
			}
			s.tbl.Stats = &st
			recordCatalogUndo(ctx, func() {
				if s.tbl.Stats == &st {
					s.tbl.Stats = old
				}
			})
		}
	}
}

// statDatum is the value of a text in the statistics of column c.
func statDatum(im *catalog.InMemory, t *catalog.Table, c *catalog.Column, text string) Datum {
	if c.Type.Class == catalog.ClassEnum && !c.Type.IsArray {
		if et := im.EnumOfColumn(c, t.DBOid); et != nil {
			if v := et.ByLabel(text); v != nil {
				return NewEnumDatum(v)
			}
		}
	}
	return NewStringDatum(text)
}

func columnStatsAt(st *catalog.TableStats, inh bool, i int) *catalog.ColumnStats {
	cols := st.Columns
	if inh {
		cols = st.InhColumns
	}
	if i >= len(cols) {
		return nil
	}
	return &cols[i]
}

func statTexts(cs *catalog.ColumnStats) (texts []*string) {
	for i := range cs.MCV {
		texts = append(texts, &cs.MCV[i].Value)
	}
	for i := range cs.Histogram {
		texts = append(texts, &cs.Histogram[i])
	}
	return texts
}

// rowTypeReader is ctx for reading the values of the row type of tbl as they are before
// its column drop goes: they come without that column.
func (o *ddlOp) rowTypeReader(tbl *catalog.Table, drop int) *Context {
	rt, ok := o.ctx.inMemory().RowTypeByOID(tbl.RowTypeOID, o.ctx.CurrentDatabaseOid)
	if !ok || drop >= len(rt.Attrs) {
		return nil
	}
	reader := *o.ctx
	reader.enumStates, reader.rowStates, reader.rangeStates, reader.userColTypes = nil, nil, nil, nil
	rt.Attrs[drop].Dropped = true
	t := catalog.Type{Name: tbl.Name, RowTypeOID: tbl.RowTypeOID, Class: catalog.ClassComposite}
	s := &rowState{ctx: &reader, typ: t}
	s.seen.Store(rowDescOf(&reader, rt))
	reader.rowStates = map[rowStateKey]*rowState{rowKeyOf(&t): s}
	return &reader
}

// rowTypeUsers are the tables with stored values of the row type of tbl, each with its
// columns that have them. PostgreSQL leaves the number of a dropped column unused, so
// it need not touch those values.
func (o *ddlOp) rowTypeUsers(tbl *catalog.Table) map[*catalog.Table][]int {
	im := o.ctx.inMemory()
	if im == nil || tbl.RowTypeOID == 0 || o.ctx.Pool == nil {
		return nil
	}
	contents := newTypeContents(o.ctx)
	users := map[*catalog.Table][]int{}
	for _, t := range im.UserRelations(contents.db) {
		if t == tbl || t.ForeignServerName != "" || catalog.TableRelkind(t) != "r" && catalog.TableRelkind(t) != "m" && catalog.TableRelkind(t) != "p" {
			continue
		}
		for i, c := range t.Columns { // another session may drop one meanwhile
			if !c.Dropped && c.Type.Class != 0 && contents.contains(contents.columnType(t, c), tbl.RowTypeOID) {
				users[t] = append(users[t], i)
			}
		}
	}
	return users
}

// rewriteRowTypeUsers gives the tables of rowTypeUsers the values that reader makes.
func (o *ddlOp) rewriteRowTypeUsers(users map[*catalog.Table][]int, reader *Context) error {
	forgetEnums(o.ctx)
	tables := slices.SortedFunc(maps.Keys(users), func(a, b *catalog.Table) int { return int(int64(a.OID) - int64(b.OID)) })
	for _, t := range tables {
		if err := o.rewriteRowValues(t, users[t], reader); err != nil {
			return err
		}
	}
	return nil
}

func (o *ddlOp) rewriteRowValues(tbl *catalog.Table, columns []int, reader *Context) error {
	ctx := o.ctx
	oldCols := tbl.Columns
	newCols := slices.Clone(oldCols)
	for _, i := range columns {
		newCols[i].MissingValue = nil // every row has the column now
	}
	recordCatalogUndo(ctx, func() { tbl.Columns = oldCols })
	forgetValues := func() error {
		tbl.Columns = newCols
		for _, i := range columns {
			if err := removeColumnStatistics(ctx, tbl.OID, int16(i+1)); err != nil {
				return err
			}
			if err := forgetIndexStatistics(ctx, tbl, i); err != nil {
				return err
			}
		}
		if old := tbl.Stats; old != nil {
			st := *old
			st.Columns, st.InhColumns = slices.Clone(old.Columns), slices.Clone(old.InhColumns)
			for _, i := range columns {
				for _, inh := range []bool{false, true} {
					if cs := columnStatsAt(&st, inh, i); cs != nil {
						*cs = catalog.ColumnStats{}
					}
				}
			}
			tbl.Stats = &st
			recordCatalogUndo(ctx, func() {
				if tbl.Stats == &st {
					tbl.Stats = old
				}
			})
		}
		return rewriteTableCatalogRows(ctx, tbl)
	}
	if len(tbl.PartitionKey) > 0 {
		return forgetValues()
	}
	if err := ctx.lockForRewrite(tbl); err != nil {
		return err
	}
	w, err := beginTableRewrite(ctx, tbl)
	if err != nil {
		return err
	}
	rows := int64(0)
	err = func() error {
		defer w.noLogical()()
		if err := w.copyToast(); err != nil {
			return err
		}
		return scanForRewrite(reader, w.oldRel, oldCols, func(row Row) error {
			var old Row
			for _, i := range columns {
				d, err := DetoastAttr(reader, w.oldRel, oldCols[i], row[i])
				if err != nil {
					return err
				}
				old = append(old, row[i])
				row[i] = d
			}
			rows++
			if err := writeHeapRow(ctx, w.newRel, newCols, row); err != nil {
				return err
			}
			for _, d := range old {
				if err := w.forgetToasted(d); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	if err != nil {
		w.abandon()
		return err
	}
	if err := w.swap(); err != nil {
		return err
	}
	if err := forgetValues(); err != nil {
		return err
	}
	return o.rebuildAfterRewrite(tbl, rows, false)
}
