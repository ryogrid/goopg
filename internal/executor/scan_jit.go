package executor

import (
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/storage"
)

// scanJit is the kernel of a sequential scan (docs/design/jit/03-programs-and-kernels.md
// §5.1). It judges the visible tuples of a page at once, before the scan returns the first
// of them, and extracts the columns of those that pass. That is not visible: a kernel
// raises no error, and the tuples that it leaves to Go are evaluated in their turn. So the
// scan can begin without a kernel, and take it at any page.
type scanJit struct {
	p      *scanProgram
	owner  *jit.Context
	entry  *jit.Entry  // from the first page on
	kernel *jit.Kernel // nil until it is compiled
	state  *jit.State

	started bool // the program can be in use by the compiler
	bitmap  bool // a tuple so far had a null bitmap

	narrow bool  // the kernel leaves tuples with a null bitmap to Go (KernelProgram.NoBitmap)
	nulls  int64 // how many it has left

	usable bool     // the parameters have values for the program
	judged bool     // sel is about the current page
	sel    []uint16 // jit.State.Run
	selAt  int
	clean  bool // the cells of scanRow that the kernel does not set are NULL

	passed, rejected, redone int64
	given                    int64 // of redone, those that count for giving up an aggregate
}

// jitFilterOnly keeps a kernel that cannot extract all columns of the scan, for the tuples
// that it rejects. Those that pass are judged once more by the ordinary code. With LLVM,
// a float8 column and 2 million rows that took 0.84 of the time if 1 % pass, compilation
// included, and 1.03 to 1.06 if half or all of them do.
const jitFilterOnly = true

const jitScanRole jit.Role = 0

// jitScanPages is the size of a table, or the number of pages that the scans with the same
// program have read, from which on the program is compiled.
var jitScanPages int64 = 256

// jitNullTuples is the number of tuples that a scan evaluates in Go because they have a null
// bitmap, before it asks for a kernel that can deform them: the first pages of a table say
// nothing about the others.
var jitNullTuples int64 = 4096

// jitProgram makes the program of the scan, or nil if it has to do without one.
func (o *seqScanOp) jitProgram(ctx *Context, slab exprTreeSlab, idx int32, info []colTypeInfo) *scanProgram {
	switch {
	case ctx.jit.Flags()&jit.PGJIT_EXPR == 0 || o.plan == nil || o.tbl == nil:
		return nil
	case o.sampleSpec != nil || o.gistSSIIdxOID != 0 || o.ginSSIIdxOID != 0 || len(o.schema) > len(o.cols):
		return nil
	}
	switch o.tbl.OID { // their ACLs are rewritten
	case catalog.TypeRelationId, catalog.AttributeRelationId, catalog.PgDatabaseRelationOID, catalog.LargeObjectMetadataRelationId:
		return nil
	}
	if o.agg != nil {
		p, refused := planAggProgram(ctx, slab, idx, o.qual, o.cols, info, o.agg)
		if p != nil {
			return p
		}
		jit.Logger().Debug("no JIT kernel for the aggregate over a sequential scan", "table", o.tbl.Name, "refused", refused)
	}
	read := make([]bool, len(o.cols))
	for i := range seqScanSurvivorWidth(o.deformBound, len(o.cols)) {
		read[i] = (o.readCols == nil || i < len(o.readCols) && o.readCols[i]) && !o.cols[i].Dropped
	}
	p, _ := planScanProgram(ctx, slab, idx, o.qual, o.cols, info, read)
	if p != nil && !p.extracts && !jitFilterOnly {
		return nil
	}
	return p
}

// openJit is the end of Open. The program is compiled at the first page at the earliest: a
// scan that is not run or has no page needs no code, and until then a join can still ask a
// scan without a qual to defer columns (armDefer).
func (o *seqScanOp) openJit() {
	if p := o.jitProgram(o.ctx, o.pfSlab, o.pfIdx, o.colInfo); p != nil {
		o.jit = &scanJit{p: p, owner: o.ctx.jit}
	}
}

// prepareJit implements jitPreparer.
func (o *seqScanOp) prepareJit(ctx *Context) error {
	info := ctx.resolveColTypes(o.cols)
	if o.plan != nil {
		applyStoredReads(ctx, o.plan, info)
	}
	var slab exprTreeSlab
	idx := noExpr
	if o.qualSet && o.qual != nil {
		idx = slab.buildQual(o.qual, ctx)
	}
	p := o.jitProgram(ctx, slab, idx, info)
	if p == nil {
		return nil
	}
	e, err := ctx.jit.Entry(o.plan, jitScanRole, p.prog)
	if e == nil {
		return jitProviderError(err)
	}
	n, _ := ctx.Pool.CachedNBlocks(ctx.Catalog.RelFileNode(o.tbl)) // the planner has asked for it
	if e.AddWork(int64(n)) >= jitScanPages || jit.Waiting() {
		e.Prepare(p.prog)
	}
	return nil
}

// awaitJit looks after the kernel at a page that the scan has just prepared, as long as
// there is none, or only a narrow one.
func (o *seqScanOp) awaitJit() error {
	s := o.jit
	if s.kernel != nil {
		return o.widenJit()
	}
	if s.entry == nil {
		if o.probeDeferFrom > 0 {
			o.jit = nil
			return nil
		}
		e, err := s.owner.Entry(o.plan, jitScanRole, s.p.prog)
		if e == nil {
			o.jit = nil
			return jitProviderError(err)
		}
		s.entry = e
	}
	worth := !s.started && (int64(o.nBlocks) >= jitScanPages || s.entry.AddWork(1) >= jitScanPages)
	if !s.started {
		for i := 0; i < len(o.vis) && !s.bitmap; i++ {
			s.bitmap = o.vis[i].bitmap != 0
		}
		s.p.prog.NoBitmap = !s.bitmap
		s.started = worth || jit.Waiting()
	}
	k, ok, err := o.ctx.jitKernel(s.entry, s.p.prog, worth)
	if !ok {
		return err
	}
	if k == nil {
		o.jit = nil
		return nil
	}
	return o.useKernel(k)
}

// widenJit replaces a narrow kernel if too many tuples are not for it.
func (o *seqScanOp) widenJit() error {
	s := o.jit
	if s.nulls >= jitNullTuples {
		s.nulls = 0
		wide := *s.p.prog
		wide.NoBitmap = false
		s.entry.Replace(&wide)
		if jit.Waiting() {
			if err := jitWaitError(s.entry.Wait(o.ctx.jitWaitContext())); err != nil {
				return err
			}
		}
	}
	if k, _ := s.entry.Kernel(); k != s.kernel {
		return o.useKernel(k)
	}
	return nil
}

// useKernel takes the kernel from the current page on.
func (o *seqScanOp) useKernel(k *jit.Kernel) error {
	s := o.jit
	if s.p.agg {
		if err := o.agg.take(); err != nil {
			return err
		}
	}
	if s.state != nil {
		s.owner.FreeBlock(s.state)
		s.state = nil
	}
	p, ok := k.Program.(*jit.KernelProgram)
	s.kernel, s.narrow = k, ok && p.RedoBitmaps()
	err := s.load(o.ctx)
	if s.p.agg && err == nil {
		o.agg.attach()
	}
	return err
}

// load gives the kernel the values that the parameters have now, for a scan or a rescan.
func (s *scanJit) load(ctx *Context) error {
	s.judged, s.clean = false, false
	if s.usable = s.p.loadParams(ctx); !s.usable {
		return nil
	}
	if s.state != nil {
		if len(s.p.params) == 0 {
			return nil
		}
		fits, err := s.state.SetConsts(s.p.values)
		if err != nil {
			return jitProviderError(err)
		}
		if fits {
			return nil
		}
		s.owner.FreeBlock(s.state)
		s.state = nil
	}
	st, err := s.kernel.NewState(s.p.values)
	if err != nil {
		return jitProviderError(err)
	}
	s.owner.Own(st)
	s.state = st
	return nil
}

// closeJit frees the state block. The code belongs to the context.
func (o *seqScanOp) closeJit() {
	s := o.jit
	if s == nil {
		return
	}
	o.jit = nil
	if o.agg != nil {
		o.agg.state = nil
	}
	if s.state != nil {
		s.owner.FreeBlock(s.state)
	}
	if s.kernel != nil {
		jit.Logger().Debug("JIT kernel of a sequential scan", "table", o.tbl.Name, "aggregates", len(s.p.prog.Aggs), "keys", len(s.p.prog.Keys), "passed", s.passed, "rejected", s.rejected, "redone", s.redone)
	}
}

// judge runs the kernel for the tuples of a page.
func (s *scanJit) judge(page storage.Page, vis []visibleTuple) {
	s.judged = s.usable && !s.p.agg && len(vis) > 0 && len(vis) <= jit.MaxRows
	if s.judged {
		s.sel, s.selAt = s.state.Run(page, unsafe.Pointer(&vis[0]), 0, len(vis)), 0
	}
}

// nextJudged goes on to the next tuple that is not rejected. With pagePass it is a row of
// the scan, in slot; with pageUnknown it is left to the ordinary code, and with pageReject
// there is none on this page.
func (o *seqScanOp) nextJudged() (pageVerdict, error) {
	s := o.jit
	if s.p.agg {
		return o.absorb()
	}
	if !s.judged {
		s.clean = false
		return pageUnknown, nil
	}
	for s.selAt < len(s.sel) {
		k := s.selAt
		s.selAt++
		o.skipRejected(int(s.sel[k] &^ jit.SelRedo))
		if s.sel[k]&jit.SelRedo != 0 {
			s.redone++
			if o.vis[o.visAt].bitmap != 0 {
				s.nulls++
			}
			s.clean = false
			return pageUnknown, nil
		}
		s.passed++
		if !s.p.extracts {
			return pageUnknown, nil
		}
		if keep, err := o.jitRow(k); keep || err != nil {
			return pagePass, err
		}
	}
	o.skipRejected(len(o.vis))
	return pageReject, nil
}

// skipRejected counts the tuples before the one at index at, which have been rejected.
func (o *seqScanOp) skipRejected(at int) {
	n := int64(at - o.visAt)
	o.visAt = at
	o.statReturned += n
	o.jit.rejected += n
	if o.filterRemoved != nil {
		*o.filterRemoved += n
	}
}

// jitRow makes the row of the tuple in entry k of the selection vector, and evaluates the
// conditions that are not in the program.
func (o *seqScanOp) jitRow(k int) (keep bool, err error) {
	s := o.jit
	v := &o.vis[o.visAt]
	o.visAt++
	o.curSlot = v.slot + 1
	bound := seqScanSurvivorWidth(o.deformBound, len(o.cols))
	if o.scanRow == nil {
		o.scanRow, o.scanSlot = acquireRow(len(o.cols)), nil
	}
	if !s.clean {
		clear(o.scanRow)
		if seqScanDeformPoison {
			poisonDeformTail(o.scanRow, 0)
		}
		s.clean = true
	}
	for i, col := range s.p.results {
		o.scanRow[col] = s.p.jitDatum(s.state, i, k, o.activePage, o.sctx)
	}
	assertRowShapeInline("seqScanOp", o.schema, len(o.scanRow))
	o.slot.schema, o.slot.row = o.schema, o.scanRow
	o.slot.hasCTID, o.slot.ctidBlock, o.slot.ctidOff = true, uint32(o.curBlock), v.slot
	o.statReturned++
	for _, idx := range s.p.rest {
		d, err := evalFastExpr(o.pfSlab, idx, &o.slot, o.ctx)
		if err != nil {
			return false, err
		}
		if d.Kind != KindBool || !d.BoolValue() {
			if o.filterRemoved != nil {
				*o.filterRemoved++
			}
			return false, nil
		}
	}
	if !o.borrowRows {
		o.slot.row = cloneRowOwnedPrefixRoom(o.scanRow, bound, 0)
	}
	return true, nil
}
