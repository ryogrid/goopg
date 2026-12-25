package executor

import (
	"errors"

	"github.com/goopg/goopg/internal/optimizer"
)

// workTable is a round's input of a recursive term.
type workTable struct {
	rows *tupleStore
	// ctes are the WITH queries that read it.
	ctes cteCache
	// depth counts the recursive queries around.
	depth int
}

// innermostWorkTable is that of the recursive term that runs, if there is one.
func (c *Context) innermostWorkTable() (t *workTable) {
	for _, x := range c.workTables {
		if t == nil || x.depth > t.depth {
			t = x
		}
	}
	return t
}

// recursiveUnionOp is nodeRecursiveunion.c: a row goes to the caller as soon as either
// term returns it, so that a LIMIT ends an endless recursion.
type recursiveUnionOp struct {
	plan      *optimizer.RecursiveUnion
	anchor    Operator
	recursive Operator
	work      *workTable
	next      *tupleStore // the intermediate table
	tables    [2]tupleStore
	recursing bool
	open      bool // the recursive term is
	// seen tracks rows already in output for UNION (non-ALL) dedup.
	seen map[string]bool
	// forms are those of the output columns in the dedup key of UNION. M0146.
	forms keyForms
	ctx   *Context
	// slot is reused across emissions (review/260831 EO2-24); the returned
	// pointer is stable and its row field is overwritten each Next, as in
	// indexScanOp (M0092-0007).
	slot MaterializedSlot
}

func newRecursiveUnionOp(p *optimizer.RecursiveUnion, anchor, recursive Operator) *recursiveUnionOp {
	return &recursiveUnionOp{plan: p, anchor: anchor, recursive: recursive}
}

func (o *recursiveUnionOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *recursiveUnionOp) Open(ctx *Context) error {
	o.ctx = ctx
	for i := range o.tables {
		stat := ctx.storageStat(o.plan, i)
		o.tables[i].reset(ctx, stat)
		stat.add(0, false)
	}
	o.work, o.next, o.recursing, o.seen = &workTable{rows: &o.tables[0]}, &o.tables[1], false, nil
	o.slot.schema = o.plan.Output()
	if !o.plan.UnionAll {
		o.seen = make(map[string]bool)
		if o.forms == nil {
			o.forms = schemaKeyForms(o.plan.Output())
		}
	}
	return o.anchor.Open(ctx)
}

func (o *recursiveUnionOp) Close() error {
	err := o.closeTerm()
	if o.work != nil {
		o.work.ctes.close(nil)
	}
	o.tables[0].close()
	o.tables[1].close()
	o.work, o.next, o.seen, o.ctx = nil, nil, nil, nil
	return errors.Join(err, o.anchor.Close())
}

func (o *recursiveUnionOp) closeTerm() error {
	if !o.open {
		return nil
	}
	o.open = false
	return o.recursive.Close()
}

// nextRound makes the intermediate table the working table.
func (o *recursiveUnionOp) nextRound() {
	o.work.ctes.close(nil)
	o.work.rows.clear()
	o.work, o.next = &workTable{rows: o.next}, o.work.rows
}

// inTerm runs f, a call into the recursive term, which finds the working table.
func (o *recursiveUnionOp) inTerm(f func() error) error {
	was := o.ctx.workTables
	tables := make(map[*optimizer.WorkTable]*workTable, len(was)+1)
	for k, v := range was {
		tables[k] = v
	}
	o.work.depth = len(was)
	tables[o.plan.Table] = o.work
	o.ctx.workTables = tables
	defer func() { o.ctx.workTables = was }()
	return f()
}

func (o *recursiveUnionOp) Next() (TupleSlot, error) {
	for !o.recursing {
		slot, err := o.anchor.Next()
		if err == EOF {
			o.recursing = true
			o.nextRound()
			break
		}
		if err != nil {
			return nil, err
		}
		if out, err := o.keep(slot); out != nil || err != nil {
			return out, err
		}
	}
	for {
		if err := o.ctx.Ctx.Err(); err != nil {
			return nil, statementCanceled(err)
		}
		if !o.open {
			if o.work.rows.count == 0 {
				return nil, EOF
			}
			if err := o.inTerm(func() error { return o.recursive.Open(o.ctx) }); err != nil {
				return nil, err
			}
			o.open = true
		}
		var slot TupleSlot
		err := o.inTerm(func() (err error) { slot, err = o.recursive.Next(); return err })
		if err == EOF {
			if err := o.closeTerm(); err != nil {
				return nil, err
			}
			o.nextRound()
			continue
		}
		if err != nil {
			return nil, err
		}
		if out, err := o.keep(slot); out != nil || err != nil {
			return out, err
		}
	}
}

// keep stores a row for the next round, and is nil for one that UNION has had already.
func (o *recursiveUnionOp) keep(slot TupleSlot) (TupleSlot, error) {
	row := slotRow(slot)
	if o.seen != nil {
		key := rowKeyTrimmed(o.ctx, row, nil, o.forms)
		if o.seen[key] {
			return nil, nil
		}
		o.seen[key] = true
	}
	r := cloneRowOwned(row)
	if err := o.next.append(r); err != nil {
		return nil, err
	}
	o.slot.row = r
	return &o.slot, nil
}

// rowKey builds a string key for row deduplication. M0097-0006.
func rowKey(row Row) string {
	return rowKeyExcluding(row, nil)
}

// rowKeyExcluding is rowKey over only the non-skipped positions. Used for
// whole-row dedup under rowmark ctid injection: a resjunk column rides the
// row (PG's resjunk tlist mark — it must survive to LockRows) but is not
// part of the dedup key, exactly as PG dedups on the distinct clause
// columns rather than the physical tuple. M0143-0009.
func rowKeyExcluding(row Row, skip map[int]bool) string {
	return rowKeyTrimmed(nil, row, skip, nil)
}

// rowKeyTrimmed is the key of a row, each column in its form: a char(20) 'x' and a
// char(5) 'x', or two texts of one array, are the same in UNION, INTERSECT, EXCEPT
// and DISTINCT. M0146.
func rowKeyTrimmed(ctx *Context, row Row, skip map[int]bool, forms keyForms) string {
	return string(appendRowKeyTrimmed(ctx, nil, row, skip, forms))
}

// appendRowKeyTrimmed appends rowKeyTrimmed's key to buf: the datumKey of each kept
// column, which is the same for an int and an equal numeric, with a zero byte
// between them. No text has one, and the key of a bytea has its length. A caller
// that reuses buf and looks the key up as map[string(buf)] allocates only for a key
// it keeps (M0122-0012 slice 70: TPC-DS Q75's UNION DISTINCT keyed ~485 K rows).
func appendRowKeyTrimmed(ctx *Context, buf []byte, row Row, skip map[int]bool, forms keyForms) []byte {
	start := len(buf)
	for i, d := range row {
		if skip[i] {
			continue
		}
		d = forms.of(ctx, i, d)
		if len(buf) > start {
			buf = append(buf, 0)
		}
		buf = appendDatumKey(buf, d)
	}
	return buf
}

// itoa converts an int to its decimal string representation.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 0, 12)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	if neg {
		buf = append([]byte{'-'}, buf...)
	}
	return string(buf)
}

// workTableScanOp reads the working table of the RecursiveUnion around it.
type workTableScanOp struct {
	plan *optimizer.WorkTableScan
	from *tupleStore
	idx  int
	rows tupleReader
	// slot is reused across emissions (review/260831 EO2-24).
	slot MaterializedSlot
}

func newWorkTableScanOp(p *optimizer.WorkTableScan) *workTableScanOp {
	return &workTableScanOp{plan: p}
}

func (o *workTableScanOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *workTableScanOp) Open(ctx *Context) error {
	t := ctx.workTables[o.plan.Table]
	if t == nil {
		return &ExecError{Code: "XX000", Message: "could not find the working table of the recursive query \"" + o.plan.Table.Name + "\""}
	}
	o.from, o.idx = t.rows, 0
	o.slot.schema = o.plan.Output()
	return nil
}

func (o *workTableScanOp) Close() error {
	o.from = nil
	return nil
}

func (o *workTableScanOp) Next() (TupleSlot, error) {
	if o.idx >= o.from.count {
		return nil, EOF
	}
	row, err := o.from.at(&o.rows, o.idx)
	if err != nil {
		return nil, err
	}
	o.slot.row = row
	o.idx++
	return &o.slot, nil
}
