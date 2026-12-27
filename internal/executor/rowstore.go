package executor

import "github.com/goopg/goopg/internal/storage"

// RowStore keeps the rows of a cursor, or of a result that a client reads in parts, up
// to work_mem in memory and the others in a file. A row has the table rows that it was
// made of behind its columns, for WHERE CURRENT OF.
type RowStore struct {
	s       tupleStore
	started bool
	first   int // the number of the first row that is still there
	width   int
	r       tupleReader
	// back are the rows from backAt on, read together for a reader that goes back.
	back   []Row
	backAt int
}

// NewRowStore returns a store for rows of width columns. ctx must have files of its own
// (NewPortalContext) which last as long as the store.
func NewRowStore(ctx *Context, width int) *RowStore {
	return &RowStore{s: tupleStore{ctx: ctx}, width: width}
}

// Append adds the row in slot, of which it makes a copy.
func (st *RowStore) Append(slot TupleSlot, tables *CursorTables) error {
	if !st.started {
		st.s.reset(st.s.ctx, nil)
		st.started = true
	}
	row := make(Row, st.width, st.width+tables.width())
	if v, ok := slot.(*VirtualSlot); ok { // whose Row makes a copy
		for i := range row {
			row[i] = v.Get(i).MaterializeArena()
		}
	} else {
		for i, d := range slot.Row()[:st.width] {
			row[i] = d.MaterializeArena()
		}
	}
	return st.s.append(tables.appendRows(row))
}

// Count is the number of rows that were added, those that are gone included.
func (st *RowStore) Count() int { return st.s.count }

// First is the number of the first row that is still there.
func (st *RowStore) First() int { return st.first }

// OnDisk tells whether the rows do not fit into work_mem.
func (st *RowStore) OnDisk() bool { return st.s.onDisk() }

// row returns row i with what follows its columns.
func (st *RowStore) row(i int) (Row, error) {
	s := &st.s
	if i >= st.backAt && i-st.backAt < len(st.back) {
		return st.back[i-st.backAt], nil
	}
	if !s.onDisk() || i <= s.first || i >= st.r.last || st.r.from.f != s.w.f {
		return s.at(&st.r, i)
	}
	// Each jump back reads up to storeIndexStep rows for one.
	at := max(s.first, i-storeIndexStep+1)
	back := make([]Row, 0, i-at+1)
	for k := at; k <= i; k++ {
		row, err := s.at(&st.r, k)
		if err != nil {
			return nil, err
		}
		back = append(back, row)
	}
	st.back, st.backAt = back, at
	return back[i-at], nil
}

// Row returns row i. It stays valid.
func (st *RowStore) Row(i int) (Row, error) {
	row, err := st.row(i)
	if err != nil {
		return nil, err
	}
	return row[:st.width:st.width], nil
}

// MadeOf returns the table rows that row i was made of.
func (st *RowStore) MadeOf(i int) ([]CursorRow, error) {
	row, err := st.row(i)
	if err != nil {
		return nil, err
	}
	var rows []CursorRow
	for m := row[st.width:]; len(m) > 0; m = m[2:] {
		rows = append(rows, CursorRow{Table: uint32(m[0].Int), TID: storage.ItemPointer{Block: storage.BlockNumber(m[1].Int >> 16), Offset: uint16(m[1].Int)}})
	}
	return rows, nil
}

// Trim gives up the rows before number to, except that a file goes only with its last
// row but one.
func (st *RowStore) Trim(to int) error {
	if to <= st.first {
		return nil
	}
	st.back = nil
	if st.OnDisk() {
		last := st.s.count - 1
		if to < last {
			return nil
		}
		var row Row
		if to == last {
			var err error
			if row, err = st.s.at(&st.r, last); err != nil {
				return err
			}
		}
		st.s.close()
		st.s.base, st.s.count, st.first = to, to, to
		if row == nil {
			return nil
		}
		return st.s.append(row)
	}
	st.first = to
	st.s.trim(to)
	return nil
}

// Close gives up all rows and the file. The store can be filled again.
func (st *RowStore) Close() {
	if st == nil {
		return
	}
	st.s.close()
	st.first, st.back, st.r = 0, nil, tupleReader{}
}

// width is the usual number of cells that appendRows adds.
func (t *CursorTables) width() int {
	if t == nil || t.locks == nil && t.scans == nil {
		return 0
	}
	return 2
}

// appendRows adds the table rows that the row which the cursor's plan has just
// returned was made of to row.
func (t *CursorTables) appendRows(row Row) Row {
	if t == nil {
		return row
	}
	if t.locks != nil {
		for _, r := range t.locks.currentRows() {
			row = appendCursorRow(row, r)
		}
	} else if src, _ := t.scans.(currentTIDProvider); src != nil {
		if rel, tid, ok := src.currentTID(); ok {
			row = appendCursorRow(row, CursorRow{t.byRel[rel], tid})
		}
	}
	return row
}

func appendCursorRow(row Row, r CursorRow) Row {
	return append(row, NewIntDatum(int64(r.Table)), NewIntDatum(int64(r.TID.Block)<<16|int64(r.TID.Offset)))
}
