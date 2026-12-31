package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// nlJit is the kernel of a nested loop's join filter (docs/design/jit §5.4), for a filter
// that does not begin with the equality for which nlFilter is faster. It judges the pairs
// of an outer row with the cached inner rows, a block at a time. A kernel raises no error,
// and the pairs that it leaves to Go are evaluated in their turn, so it is not visible that
// it judges pairs which an earlier match makes superfluous.
type nlJit struct {
	pairs  int64 // that Go has judged while there was no kernel, over all rescans of the join
	native int64 // that the kernel has judged
	p      *joinProgram
	owner  *jit.Context
	entry  *jit.Entry  // from nlJitPairs on
	kernel *jit.Kernel // nil until it is compiled
	state  *jit.State

	never  bool // it cannot be compiled
	off    bool // until the next rescan of the join
	blocks []*jit.JoinBlock
	rows   int   // the first rows of the cache, which are in the blocks
	size   int64 // of the blocks

	// About the current outer row.
	loaded, usable bool
	sel            []uint16 // the rows before judged that have not been returned
	base, judged   int
	step           int // how many rows to judge at once
}

const jitJoinRole jit.Role = 0

// nlJitPairs is the number of pairs after which the kernel is compiled: Go takes about as
// long for them as the compiler does. From then on the join asks after every
// nlJitAskPairs pairs whether it is ready.
var nlJitPairs int64 = 1 << 16

const nlJitAskPairs = 256

// newNLJit returns the state for a new run of the join, or nil if it has to do without a
// kernel.
func newNLJit(o *joinOp, mat *materializeOp, lw int) *nlJit {
	ctx := o.ctx
	if ctx == nil || ctx.jit == nil || ctx.jit.Flags()&jit.PGJIT_EXPR == 0 ||
		mat == nil || lw <= 0 || o.plan.Predicate == nil || o.probeQual != nil {
		return nil
	}
	if old := o.nlJit; old != nil && old.owner == ctx.jit {
		if old.never {
			return nil
		}
		*old = nlJit{pairs: old.pairs, native: old.native, p: old.p, owner: old.owner, entry: old.entry, kernel: old.kernel, state: old.state}
		if old.kernel != nil {
			old.off = !loadJitParams(ctx, old.p.params, old.p.values)
		}
		return old
	}
	o.closeNLJit()
	o.nlJit = &nlJit{owner: ctx.jit}
	return o.nlJit
}

// closeNLJit frees the state block. The code belongs to the context, which has it at once
// when the join is opened again, so the pairs count on.
func (o *joinOp) closeNLJit() {
	j := o.nlJit
	if j == nil {
		return
	}
	o.nlJit = &nlJit{owner: j.owner, pairs: j.pairs, never: j.never}
	if j.state != nil {
		j.owner.FreeBlock(j.state)
	}
	if j.kernel != nil {
		jit.Logger().Debug("JIT kernel of a nested loop", "pairs", j.native)
	}
}

// awaitJit looks after the kernel. Until it is there the join goes on in Go.
func (o *joinOp) awaitJit(lw int) error {
	j := o.nlJit
	if j.entry == nil {
		if err := o.requestJit(lw); err != nil || j.never {
			return err
		}
	}
	k, ok, err := o.ctx.jitKernel(j.entry, j.p.prog, true)
	if ok {
		j.kernel, j.never = k, k == nil
		j.off = k == nil || !loadJitParams(o.ctx, j.p.params, j.p.values)
	}
	return err
}

// requestJit makes the program.
func (o *joinOp) requestJit(lw int) error {
	j := o.nlJit
	var cols []catalog.Column
	for _, s := range []optimizer.Schema{o.left.Schema(), o.right.Schema()} {
		for i := range s {
			cols = append(cols, catalog.Column{Name: s[i].Name, Type: s[i].Type})
		}
	}
	if j.p, _ = planJoinProgram(o.ctx, o.plan.Predicate, cols, lw); j.p == nil {
		j.never = true
		return nil
	}
	e, err := j.owner.Entry(o.plan, jitJoinRole, j.p.prog)
	j.entry, j.never = e, e == nil
	return jitProviderError(err)
}

// load gives the kernel the values of an outer row.
func (j *nlJit) load(row Row) error {
	if j.usable = len(row) == j.p.lw && j.p.loadOuter(row); !j.usable {
		return nil
	}
	if j.state != nil {
		fits, err := j.state.SetConsts(j.p.values)
		if fits || err != nil {
			return jitProviderError(err)
		}
		j.owner.FreeBlock(j.state)
		j.state = nil
	}
	st, err := j.kernel.NewState(j.p.values)
	if err != nil {
		return jitProviderError(err)
	}
	j.owner.Own(st)
	j.state = st
	return nil
}

// fill adds rows of the cache, on the conditions of nlFilter.fill.
func (j *nlJit) fill(b *materialBuffer) (ok bool) {
	at := j.rows % jit.BlockRows
	if at == 0 {
		j.blocks = append(j.blocks, jit.NewJoinBlock(j.p.prog))
	} else {
		j.size -= j.blocks[len(j.blocks)-1].Size()
	}
	block := j.blocks[len(j.blocks)-1]
	for to := min(b.count, j.rows+max(j.rows, 64), j.rows+jit.BlockRows-at); j.rows < to; j.rows++ {
		row, err := b.rowAt(j.rows)
		if err != nil {
			return false
		}
		j.p.add(block, row)
	}
	j.size += block.Size()
	return !b.onDisk() && (b.limit <= 0 || b.bytes+j.size <= b.limit)
}

// judgeInner moves the inner side to the next cached row whose join filter is not known to
// be false or NULL. passes is true if it is known to be true. found is false if it only
// came to the end of a block.
func (m *nlJoinStream) judgeInner() (found, passes bool, err error) {
	j := m.jit
	if j.kernel == nil {
		if j.pairs++; j.pairs <= nlJitPairs || j.entry != nil && j.pairs%nlJitAskPairs != 0 {
			return true, false, nil
		}
		if err := m.o.awaitJit(m.lw); err != nil {
			return false, false, err
		}
		if j.never {
			m.jit = nil
		}
		if j.kernel == nil {
			return true, false, nil
		}
	}
	if j.off {
		return true, false, nil
	}
	if !j.loaded {
		if err := j.load(m.outerRow); err != nil {
			return false, false, err
		}
		j.loaded, j.sel, j.judged, j.step = true, nil, m.innerIdx, jit.BlockRows
		if m.semiAnti || m.o.plan.InnerUnique || m.o.plan.NoMatch && !m.fillInner {
			j.step = 16 // the first rows can be all that matter
		}
	}
	if !j.usable {
		return true, false, nil
	}
	if len(j.sel) == 0 {
		if m.rejectInner(j.judged); m.innerIdx == m.mat.buf.count {
			return false, false, nil
		}
		for j.rows <= m.innerIdx {
			if !j.fill(&m.mat.buf) {
				j.off, j.blocks = true, nil
				return true, false, nil
			}
		}
		n, first := m.innerIdx/jit.BlockRows, m.innerIdx%jit.BlockRows
		count := min(j.blocks[n].Rows, first+j.step)
		j.step = min(4*j.step, jit.BlockRows)
		j.base = n * jit.BlockRows
		j.judged = j.base + count
		j.native += int64(count - first)
		if j.sel = j.state.RunJoin(j.blocks[n], first, count); len(j.sel) == 0 {
			m.rejectInner(j.judged)
			return false, false, nil
		}
	}
	s := j.sel[0]
	j.sel = j.sel[1:]
	m.rejectInner(j.base + int(s&^jit.SelRedo))
	return true, j.p.whole && s&jit.SelRedo == 0, nil
}
