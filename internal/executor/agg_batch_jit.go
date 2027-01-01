package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
)

// aggBatch is the kernel of an aggregate whose input is not a sequential scan, or one whose
// filter has no kernel (docs/design/jit/03-programs-and-kernels.md §5.3). Go reads the rows
// and finds the group of each one, as without a kernel. Then it copies the columns that the
// aggregates read into a block, with the number of the group, and the kernel computes the
// arguments and the transitions for the whole block.
//
// So a row is aggregated later than it is read. If something fails in between, failed has
// the rows before aggregated first, as one of them may fail, too. A row that the kernel
// leaves to Go is made again from the block. As with aggJit, the states of the kernel are
// merged into those of a group before Go advances it, and at the end.
type aggBatch struct {
	kernelAggs
	rows   int64 // that Go has aggregated while there was no kernel, over all runs
	owner  *jit.Context
	p      *joinProgram // of rows that have only an inner side
	entry  *jit.Entry
	kernel *jit.Kernel // nil until it is compiled
	never  bool        // it cannot be compiled

	block         *jit.RowBlock
	offered, left int64            // the rows of this run, and those of them that were left to Go
	total, redone int64            // the same of all runs
	slot          MaterializedSlot // a row of the block, for Go
}

const jitAggRole jit.Role = 0

// jitAggRows is the number of rows after which the kernel is compiled. Go takes about as
// long for the transitions of so many as the compiler does.
var jitAggRows int64 = 1 << 14

const (
	// jitAskRows is after how many rows the aggregate asks again whether the kernel is ready.
	jitAskRows = 256
	// jitBatchStrings is the size of the strings in a block with which it is full.
	jitBatchStrings = 1 << 20
	// jitGroupRows is the number of rows after which there have to be more rows than groups:
	// a merge takes longer than the transitions of a row.
	jitGroupRows = 1 << 14
)

// tooManyGroups reports whether nearly each row has a group of its own.
func tooManyGroups(groups int, rows int64) bool { return int64(groups)*4 > rows*3 }

// planBatchProgram compiles the transitions of op over rows with the given columns.
func planBatchProgram(ctx *Context, a *kernelAggs, cols []catalog.Column) (*joinProgram, string) {
	b := newJitBuilder(ctx, cols, ctx.resolveColTypes(cols))
	p := &joinProgram{whole: true, exact: true}
	b.join = p
	b.prog.Kind = jit.KernelAggBatch
	if b.prog.Groups = 1; len(a.op.plan.GroupExprs) > 0 {
		b.prog.Groups = jit.MaxGroups
	}
	if !b.section(func() bool { return a.transitions(b) }) {
		return nil, b.refused
	}
	return p.finish(b)
}

// beginBatch is called when the child is open.
func (o *aggregateOp) beginBatch() error {
	o.batch = nil
	if !o.takesBatches || o.ctx.jit == nil || o.ctx.jit.Flags()&jit.PGJIT_EXPR == 0 {
		return nil
	}
	if o.jit != nil && o.jit.scan.jit != nil && o.jit.scan.jit.p.agg {
		return nil // the kernel of the scan does it
	}
	a := o.batchJit
	if a == nil || a.owner != o.ctx.jit {
		o.closeBatch()
		a = &aggBatch{kernelAggs: kernelAggs{op: o}, owner: o.ctx.jit}
		o.batchJit = a
	}
	if a.never {
		return nil
	}
	a.reset(nil)
	a.offered, a.left = 0, 0
	o.batch = a
	if a.kernel != nil {
		return a.load()
	}
	return nil
}

// closeBatch frees the state block. The code belongs to the context.
func (o *aggregateOp) closeBatch() {
	a := o.batchJit
	o.batch, o.batchJit = nil, nil
	if a == nil {
		return
	}
	if a.state != nil {
		a.owner.FreeBlock(a.state)
	}
	if a.kernel != nil {
		jit.Logger().Debug("JIT kernel of an aggregate", "aggregates", len(a.values), "rows", a.total, "redone", a.redone)
	}
}

// failed is called with an error at a row. It returns the error of a row before, if one of
// those that wait in the block has one.
func (o *aggregateOp) failed(err error) error {
	if o.batch != nil {
		if first := o.batch.flush(); first != nil {
			return first
		}
	}
	return err
}

// ask looks after the kernel at a row that Go aggregates because there is none.
func (a *aggBatch) ask() error {
	if a.rows++; !jit.Waiting() && (a.rows < jitAggRows || a.rows%jitAskRows != 0) {
		return nil
	}
	o := a.op
	if a.entry == nil {
		if h := o.hashed; h != nil && h.rows >= jitGroupRows && tooManyGroups(len(h.founded), h.rows) {
			o.batch = nil
			return nil
		}
		s := o.child.Schema()
		cols := make([]catalog.Column, len(s))
		for i := range s {
			cols[i] = catalog.Column{Name: s[i].Name, Type: s[i].Type}
		}
		var refused string
		if a.p, refused = planBatchProgram(o.ctx, &a.kernelAggs, cols); a.p == nil {
			jit.Logger().Debug("no JIT kernel for an aggregate", "refused", refused)
			a.never, o.batch = true, nil
			return nil
		}
		var err error
		if a.entry, err = a.owner.Entry(o.plan, jitAggRole, a.p.prog); a.entry == nil {
			a.never, o.batch = true, nil
			return jitProviderError(err)
		}
		a.slot.schema, a.slot.row = s, make(Row, len(s))
	}
	k, ok, err := o.ctx.jitKernel(a.entry, a.p.prog, true)
	if err != nil || !ok {
		return err
	}
	if k == nil {
		a.never, o.batch = true, nil
		return nil
	}
	a.kernel, a.block = k, jit.NewRowBlock(a.p.prog)
	return a.load()
}

// load gives the kernel the values that the parameters have now.
func (a *aggBatch) load() error {
	if !loadJitParams(a.op.ctx, a.p.params, a.p.values) {
		a.op.batch = nil
		return nil
	}
	if a.state != nil {
		if len(a.p.params) == 0 {
			return nil
		}
		fits, err := a.state.SetConsts(a.p.values)
		if fits || err != nil {
			return jitProviderError(err)
		}
		a.owner.FreeBlock(a.state)
		a.state = nil
	}
	st, err := a.kernel.NewState(a.p.values)
	if err != nil {
		return jitProviderError(err)
	}
	a.owner.Own(st)
	a.state = st
	return nil
}

// add is called for each row, when its group is known. taken is false if Go has to aggregate
// the row now.
func (a *aggBatch) add(gr *groupRuntime, slot TupleSlot) (taken bool, err error) {
	if a.kernel == nil {
		if err := a.ask(); err != nil || a.kernel == nil || a.op.batch == nil {
			return false, err
		}
	}
	if !a.knows(gr) && !a.number(gr) {
		if err := a.flush(); err != nil {
			return false, err
		}
		return false, a.stop()
	}
	b := a.block
	if !a.p.put(b, slot) {
		a.offered++
		a.left++
		if err := a.flush(); err != nil || a.op.batch == nil {
			return false, err
		}
		return false, a.merge(int(gr.jitNo - 1))
	}
	b.SetGroup(b.Rows, int(gr.jitNo-1))
	b.Rows++
	if b.Rows == jit.BlockRows || len(b.Strings) >= jitBatchStrings {
		return true, a.flush()
	}
	return true, nil
}

// flush aggregates the rows of the block. The kernel is given up for the rest of the run by
// the rule for aggJit, or if there are too many groups.
func (a *aggBatch) flush() error {
	b := a.block
	if b == nil {
		return nil
	}
	defer b.Clear()
	a.offered += int64(b.Rows)
	a.total += int64(b.Rows)
	for first := 0; first < b.Rows; {
		stop := a.state.RunBatch(b, first)
		if stop == b.Rows {
			break
		}
		a.left++
		a.redone++
		gr := a.groups[b.Group(stop)]
		if err := a.merge(b.Group(stop)); err != nil {
			return err
		}
		if err := a.op.advanceGroup(gr, a.row(stop)); err != nil {
			return err
		}
		first = stop + 1
	}
	if a.left >= jitAggRedos && a.left*jitAggRedoShare > a.offered || a.offered >= jitGroupRows && tooManyGroups(len(a.groups), a.offered) {
		return a.stop()
	}
	return nil
}

// stop ends the use of the kernel for this run. The block is empty.
func (a *aggBatch) stop() error {
	a.op.batch = nil
	return a.mergeAll()
}

// end is called when there are no more rows. With files, those of the next one follow.
func (a *aggBatch) end() error {
	if a.kernel == nil {
		return nil
	}
	if err := a.flush(); err != nil || a.op.batch == nil {
		return err
	}
	return a.mergeAll()
}

// row is row i of the block, with the columns that the aggregates read.
func (a *aggBatch) row(i int) TupleSlot {
	for n := range a.p.inner {
		c, d := &a.p.inner[n], NullDatum
		if a.block.Columns[n].State[i] != jit.CellNull {
			switch v := a.block.Value(n, i, c.kind); v.Class {
			case jit.ClassNone: // it is only tested for NULL
				d = NewBoolDatum(true)
			case jit.ClassStr:
				d = NewStringDatum(v.Str)
			default:
				d = jitScalar(c.kind, c.tstz, v.Int, v.Scale)
			}
		}
		a.slot.row[c.col] = d
	}
	return &a.slot
}

// put copies the columns of a row behind the last one of the block. It returns false if a
// value is not one that a scan would have for the type of its column.
func (p *joinProgram) put(b *jit.RowBlock, slot TupleSlot) bool {
	i := b.Rows
	for n := range p.inner {
		c, to := &p.inner[n], &b.Columns[n]
		var d *Datum
		switch s := slot.(type) {
		case *VirtualSlot:
			d = s.cell(c.col)
		case *PackedSlot:
			d = s.cell(c.col)
		case *MaterializedSlot:
			if c.col < len(s.row) {
				d = &s.row[c.col]
			}
		}
		if d == nil {
			v := slot.Get(c.col)
			d = &v
		}
		if d.Kind == KindNull {
			to.Val[i], to.Aux[i], to.State[i] = 0, 0, jit.CellNull
			continue
		}
		val, aux, ok := d.Int, int32(0), false
		switch c.kind.Class() {
		case jit.ClassNone:
			val, ok = 0, true
		case jit.ClassInt:
			ok = d.Kind == KindInt
		case jit.ClassDec:
			aux, ok = int32(d.Scale), d.Kind == KindNumeric && d.Flags == 0 && d.Scale >= 0
		case jit.ClassStr:
			if ok = d.Kind == KindString; ok {
				s := stringValueInline(d)
				val, aux = int64(len(b.Strings)), int32(len(s))
				b.Strings = append(b.Strings, s...)
			}
		case jit.ClassBool:
			if val, ok = 0, d.Kind == KindBool; ok && d.BoolValue() {
				val = 1
			}
		case jit.ClassTime:
			ok = d.Kind == KindTime && d.Scale == 0 && d.TimeSub == jitScalar(c.kind, c.tstz, val, 0).TimeSub
		}
		if !ok {
			return false
		}
		to.Val[i], to.Aux[i], to.State[i] = val, aux, jit.CellValue
	}
	return true
}
