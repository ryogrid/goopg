package executor

import (
	"fmt"
	"io"
	"math"
	"math/big"
	"math/bits"
	"os"
	"strings"
	"unsafe"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/optimizer"
)

// hashAgg is a hashed aggregation of one grouping set that keeps to hash_mem, as
// nodeAgg.c does with hash_agg_enter_spill_mode: once the groups fill the memory, a
// row of a group that is not there is saved in one of several files by the hash of its
// key. Each file is aggregated in the same way after the groups in memory are returned.
// All rows of a group are together and in their order, in memory or in one file.
type hashAgg struct {
	o   *aggregateOp
	ctx *Context

	limit     int64 // bytes, 0 for none
	used      int64
	groupSize int64 // without the text of its key

	factory groupFactory
	ints    *intGroupTable // while all keys are integers (datumToInt64Key)
	intKeys []int64        // of founded, as long as there is ints
	groups  map[string]*groupRuntime
	founded []*groupRuntime
	next    int // of founded, to return

	expect float64 // rows of this pass
	rows   int64   // read in this pass
	depth  uint    // bits of the hash that the earlier passes have used

	files   []aggFile // of this pass, by the hash
	pending []aggFile

	live     []bool // the columns that the aggregation reads, nil for all
	spillRow Row
	scratch  []aggRuntime // of plain aggregates, for the group of the row
	keepsRow bool
	grows    bool // the state of a group keeps its rows, as array_agg does
	slot     MaterializedSlot
	stat     *hashAggStat // nil without EXPLAIN ANALYZE
}

// hashAggStat is what EXPLAIN ANALYZE tells about a hashed aggregation.
type hashAggStat struct {
	peak, disk int64 // bytes
	batches    int
}

// hashAggLine is the line of show_hashagg_info, "" if there is nothing to say.
func (r *subPlanReg) hashAggLine(n optimizer.Node, costs bool) string {
	if r == nil {
		return ""
	}
	var parts []string
	if costs && r.hashMemLimit > 0 {
		if label := describePlan(n, nil); strings.HasSuffix(label, "HashAggregate") || strings.HasSuffix(label, "MixedAggregate") {
			if planned := optimizer.HashAggPlannedPartitions(n, r.hashMemLimit); planned > 0 {
				parts = append(parts, fmt.Sprintf("Planned Partitions: %d", planned))
			}
		}
	}
	if s := r.hashAggs[n]; s != nil {
		parts = append(parts, s.line())
	}
	return strings.Join(parts, "  ")
}

func (s *hashAggStat) line() string {
	// An empty table of PostgreSQL has some kB too.
	line := fmt.Sprintf("Batches: %d  Memory Usage: %dkB", s.batches, 24+(s.peak+1023)/1024)
	if s.batches > 1 {
		line += fmt.Sprintf("  Disk Usage: %dkB", (s.disk+1023)/1024)
	}
	return line
}

// measure notes the memory and the files after a pass.
func (h *hashAgg) measure() {
	var disk int64
	for _, f := range h.pending {
		if st, err := os.Stat(f.path); err == nil {
			disk += st.Size()
		}
	}
	h.stat.peak, h.stat.disk = max(h.stat.peak, h.used), max(h.stat.disk, disk)
}

type aggFile struct {
	w     *spillWriter
	path  string
	rows  int64
	depth uint
}

// minHashAggGroups are kept in any case, so that each pass gets on.
const minHashAggGroups = 64

// hashesOneSet tells whether Open can leave the node to a hashAgg. The other forms
// have several sets, or hand the groups to another node by their keys.
func (o *aggregateOp) hashesOneSet() bool {
	return o.plan.Strategy == optimizer.AggStrategyHashed && o.plan.Mode == optimizer.AggModeSimple &&
		o.plan.GroupingSets == nil && len(o.plan.GroupExprs) > 0 && !aggEmitFoundedDisabled
}

// newHashAgg prepares the aggregation of o for the node p, which EXPLAIN shows.
func newHashAgg(o *aggregateOp, ctx *Context, p optimizer.Node) *hashAgg {
	h := &hashAgg{o: o, ctx: ctx, expect: float64(optimizer.EstimateRows(o.plan.Child))}
	state := unsafe.Sizeof(aggRuntime{})
	h.keepsRow = !aggregateBorrowsGatherRows(o.plan)
	if !h.keepsRow {
		h.scratch, state = make([]aggRuntime, len(o.plan.Aggs)), unsafe.Sizeof(plainAggState{})
	}
	h.groupSize = int64(countVarianceAggs(o.plan))*int64(unsafe.Sizeof(varianceState{})) + int64(unsafe.Sizeof(groupRuntime{})) + int64(len(o.plan.Aggs))*int64(state) +
		int64(unsafe.Sizeof(intGroupEntry{}))*2 + 16
	if ctx.limits().WorkMem > 0 && !aggPlanUsesCTID(o.plan) { // a saved row has no ctid
		h.limit = hashsize.HashMemLimit(ctx.limits().WorkMem, ctxHashMemMultiplier(ctx))
		h.live = consumerLiveColumns(aggConsumerExprs(o.plan))
		h.grows = h.keepsRow
	}
	h.reset()
	if ctx.HashAggStats != nil {
		h.stat = ctx.HashAggStats[p]
		if h.stat == nil {
			h.stat = &hashAggStat{batches: 1}
			ctx.HashAggStats[p] = h.stat
		}
	}
	return h
}

func (h *hashAgg) reset() {
	h.ints, h.intKeys, h.groups = nil, nil, nil
	if len(h.o.plan.GroupExprs) == 1 && !aggIntLaneDisabled {
		h.ints = newIntGroupTable()
	} else {
		h.groups = make(map[string]*groupRuntime)
	}
	h.factory = groupFactory{o: h.o, scratch: h.scratch}
	h.founded, h.next, h.used, h.rows = nil, 0, 0, 0
}

// fill aggregates the rows of next and saves those that find no memory.
func (h *hashAgg) fill(next func() (TupleSlot, error)) error {
	o := h.o
	set := make([]int, len(o.plan.GroupExprs))
	for i := range set {
		set[i] = i
	}
	for {
		slot, err := next()
		if err == EOF {
			if o.jit != nil {
				if err := o.jit.end(); err != nil {
					return err
				}
			}
			break
		}
		if err != nil {
			return err
		}
		if h.ctx.Ctx != nil {
			if err := h.ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		h.rows++
		vals, err := o.evalGroupValsScratch(slot)
		if err != nil {
			return err
		}
		var gr *groupRuntime
		var key int64
		if h.ints != nil {
			var ok bool
			if key, ok = datumToInt64Key(vals[0]); ok {
				gr = h.ints.get(key)
			} else {
				h.keysAreText()
			}
		}
		if h.ints == nil {
			o.gkBuf = o.appendGroupKey(o.gkBuf[:0], 0, set, vals, false)
			gr = h.groups[string(o.gkBuf)]
		}
		if gr == nil {
			if h.full() {
				var hash uint32
				if h.ints != nil {
					hash = joinBatchHashInt64(key)
				} else {
					hash = hashKeyBytes(o.gkBuf)
				}
				if err := h.save(hash, slot); err != nil {
					return err
				}
				continue
			}
			if gr, err = h.factory.newGroup(0, set, vals, slot); err != nil {
				return err
			}
			if h.ints != nil {
				h.ints.put(key, gr)
				h.intKeys = append(h.intKeys, key)
				h.used += h.groupSize + estimatedRowBytes(gr.groupValues)
			} else {
				h.groups[string(o.gkBuf)] = gr
				h.used += h.groupSize + estimatedRowBytes(gr.groupValues) + int64(len(o.gkBuf))
			}
			h.used += estimatedRowBytes(gr.passthroughVals)
			h.founded = append(h.founded, gr)
		}
		if o.jit != nil {
			if err := o.jit.enter(gr); err != nil {
				return err
			}
		}
		for i := range gr.plain {
			gr.plain[i].load(&h.scratch[i])
		}
		if err := o.advanceGroup(gr, slot); err != nil {
			return err
		}
		for i := range gr.plain {
			gr.plain[i].store(&h.scratch[i])
		}
		if h.grows {
			h.used += estimatedRowBytes(h.liveCells(slot))
		}
	}
	for _, f := range h.files {
		if f.w == nil {
			continue
		}
		err := f.w.Close()
		f.w = nil
		h.pending = append(h.pending, f)
		if err != nil {
			return err
		}
	}
	h.files = nil
	if h.stat != nil {
		h.measure()
	}
	return nil
}

// keysAreText files the groups by the text of their key, which is the same for an
// integer whether it came through h.ints or not.
func (h *hashAgg) keysAreText() {
	h.groups = make(map[string]*groupRuntime, len(h.founded))
	for i, k := range h.intKeys {
		h.groups[canonicalNumericKey(k, 0)] = h.founded[i]
	}
	h.ints, h.intKeys = nil, nil
}

func (h *hashAgg) full() bool {
	return h.files != nil || h.limit > 0 && h.used > h.limit && len(h.founded) >= minHashAggGroups && h.depth < 32
}

// save writes the row to a file of this pass.
func (h *hashAgg) save(hash uint32, slot TupleSlot) error {
	if h.files == nil {
		h.files = make([]aggFile, h.numFiles())
	}
	f := &h.files[int(hash<<h.depth>>(32-h.fileBits()))]
	if f.w == nil {
		w, err := newSpillWriter(h.ctx)
		if err != nil {
			return err
		}
		f.w, f.path, f.depth = w, w.Path(), h.depth+h.fileBits()
	}
	f.rows++
	return f.w.WriteRowHashed(hash, h.liveCells(slot))
}

// liveCells is the row with nulls for the columns that nobody reads, until the next call.
func (h *hashAgg) liveCells(slot TupleSlot) Row {
	row := h.spillRow[:0]
	if vs, ok := slot.(*VirtualSlot); ok {
		for i := range vs.Width() {
			if h.live == nil || i < len(h.live) && h.live[i] {
				row = append(row, vs.Get(i))
			} else {
				row = append(row, NullDatum)
			}
		}
	} else {
		row = append(row, slotRow(slot)...)
		if h.live != nil {
			for i := range row {
				if i >= len(h.live) || !h.live[i] {
					row[i] = NullDatum
				}
			}
		}
	}
	h.spillRow = row
	return row
}

func (h *hashAgg) fileBits() uint { return uint(bits.TrailingZeros(uint(len(h.files)))) }

// numFiles is hash_choose_num_partitions: enough for each to fit in memory, but with
// buffers of a quarter of it at most. The groups are estimated from the rows so far.
func (h *hashAgg) numFiles() int {
	rows := h.rows
	if h.o.jit != nil {
		rows += h.o.jit.taken
	}
	groups := h.expect * float64(len(h.founded)) / float64(rows)
	size := float64(h.used) / float64(len(h.founded))
	n := 1 + 1.5*groups*size/float64(h.limit)
	n = min(n, float64(h.limit)/4/hashsize.FileBufferBytes, 1024)
	n = max(n, 4)
	return 1 << min(uint(math.Ceil(math.Log2(n))), 32-h.depth)
}

// nextRow returns the row of the next group.
func (h *hashAgg) nextRow() (Row, error) {
	gr, err := h.nextGroup()
	if err != nil {
		return nil, err
	}
	for i := range gr.plain {
		gr.plain[i].load(&h.scratch[i])
	}
	return h.o.finalizeGroup(gr)
}

// nextGroup returns the groups in memory and then those of the files.
func (h *hashAgg) nextGroup() (*groupRuntime, error) {
	for h.next >= len(h.founded) {
		if len(h.pending) == 0 {
			h.reset()
			return nil, EOF
		}
		f := h.pending[len(h.pending)-1]
		h.pending = h.pending[:len(h.pending)-1]
		if err := h.load(f); err != nil {
			return nil, err
		}
	}
	if h.next&0xFFF == 0 && h.ctx.Ctx != nil {
		if err := h.ctx.Ctx.Err(); err != nil {
			return nil, statementCanceled(err)
		}
	}
	gr := h.founded[h.next]
	h.founded[h.next] = nil
	h.next++
	return gr, nil
}

func (h *hashAgg) load(f aggFile) error {
	r, err := h.ctx.openSpillFile(f.path)
	if err != nil {
		h.ctx.removeSpillFile(f.path)
		return err
	}
	defer func() {
		r.closeKeepFile()
		h.ctx.removeSpillFile(f.path)
	}()
	h.reset()
	if h.stat != nil {
		h.stat.batches++
	}
	h.depth, h.expect = f.depth, float64(f.rows)
	h.slot.schema = h.o.child.Schema()
	var row Row
	return h.fill(func() (TupleSlot, error) {
		if h.keepsRow {
			row = nil
		}
		var err error
		if _, row, err = r.ReadRowHashedInto(row); err == io.EOF {
			return nil, EOF
		} else if err != nil {
			return nil, err
		}
		h.slot.row = row
		return &h.slot, nil
	})
}

func (o *aggregateOp) closeHashed() {
	h := o.hashed
	if h == nil {
		return
	}
	for _, f := range h.files {
		if f.w != nil {
			f.w.Close()
			h.ctx.removeSpillFile(f.path)
		}
	}
	for _, f := range h.pending {
		h.ctx.removeSpillFile(f.path)
	}
	o.hashed = nil
}

// groupFactory makes groups. A group lives until the aggregate finishes, so its
// runtime, its aggregate states and its key row are carved from chunks: one
// allocation per groupChunkGroups groups instead of three per group (M0122-0012
// slice 68; TPC-DS Q39 founds 540 K groups per statement). Every piece is fresh and
// zeroed, and the states' capacity is capped so no append reaches a neighbour.
type groupFactory struct {
	o      *aggregateOp
	groups []groupRuntime
	aggs   []aggRuntime
	values rowChunk

	scratch   []aggRuntime // if not nil, the groups have plain states
	plain     []plainAggState
	variances []varianceState
}

// plainAggState holds the fields of an aggRuntime that count, sum, avg, min and max use
// (aggregateBorrowsGatherRows), a fifth of its size. A variance has more in variance.
type plainAggState struct {
	value, numericSum Datum
	sum, count        int64
	floatSx, floatM2  float64
	floatSpecial      floatSpecialKind
	hasValue          bool
	variance          *varianceState // nil if the aggregate is another one
}

// varianceState holds the exact sums of var_pop, stddev_samp and so on.
type varianceState struct {
	intExact, int128On, numericExact bool
	sx128, sxx128                    int128
	intSx, intSxx                    *big.Int
	numericSx, numericSxx            *big.Rat
	numericScale                     int
}

func countVarianceAggs(p *optimizer.Aggregate) (n int) {
	for i := range p.Aggs {
		if isVarianceAgg(p.Aggs[i].Name) {
			n++
		}
	}
	return n
}

func (p *plainAggState) load(st *aggRuntime) {
	st.value, st.numericSum, st.sum, st.count = p.value, p.numericSum, p.sum, p.count
	st.floatSx, st.floatM2, st.floatSpecial, st.hasValue = p.floatSx, p.floatM2, p.floatSpecial, p.hasValue
	if v := p.variance; v != nil {
		st.intExact, st.int128On, st.numericExact = v.intExact, v.int128On, v.numericExact
		st.sx128, st.sxx128, st.intSx, st.intSxx = v.sx128, v.sxx128, v.intSx, v.intSxx
		st.numericSx, st.numericSxx, st.numericScale = v.numericSx, v.numericSxx, v.numericScale
	}
}

func (p *plainAggState) store(st *aggRuntime) {
	p.value, p.numericSum, p.sum, p.count = st.value, st.numericSum, st.sum, st.count
	p.floatSx, p.floatM2, p.floatSpecial, p.hasValue = st.floatSx, st.floatM2, st.floatSpecial, st.hasValue
	if v := p.variance; v != nil {
		v.intExact, v.int128On, v.numericExact = st.intExact, st.int128On, st.numericExact
		v.sx128, v.sxx128, v.intSx, v.intSxx = st.sx128, st.sxx128, st.intSx, st.intSxx
		v.numericSx, v.numericSxx, v.numericScale = st.numericSx, st.numericSxx, st.numericScale
	}
}

// newGroup founds a group of grouping set si, with the columns set, from its first
// input row.
func (f *groupFactory) newGroup(si int, set []int, allVals Row, slot TupleSlot) (*groupRuntime, error) {
	o := f.o
	// The passthrough (functionally determined) columns are those of the first row.
	var ptVals Row
	if len(o.plan.Passthrough) > 0 {
		ptVals = make(Row, len(o.plan.Passthrough))
		for i, expr := range o.plan.Passthrough {
			v, err := evalExprSlot(expr, slot, o.ctx)
			if err != nil {
				return nil, err
			}
			ptVals[i] = o.retain(v)
		}
	}
	var gv Row
	if len(o.plan.GroupExprs) > 0 {
		// A column rolled up away at this level is NULL — the SQL standard's value
		// for it, and what makes GROUPING(...) necessary to tell it from a real one.
		// A fresh chunk row is already NULL throughout.
		gv = f.values.take(len(o.plan.GroupExprs))
		for _, ci := range set {
			gv[ci] = o.retain(allVals[ci]) // of this row only (M0145-0008f)
		}
	}
	if len(f.groups) == 0 {
		f.groups = make([]groupRuntime, groupChunkGroups)
	}
	g := &f.groups[0]
	f.groups = f.groups[1:]
	n := len(o.plan.Aggs)
	if n == 0 {
		g.aggs = make([]aggRuntime, 0)
	} else if f.scratch != nil {
		if len(f.plain) < n {
			f.plain = make([]plainAggState, n*groupChunkGroups)
		}
		g.aggs, g.plain = f.scratch, f.plain[:n:n]
		f.plain = f.plain[n:]
		for i := range g.plain {
			if !isVarianceAgg(o.plan.Aggs[i].Name) {
				continue
			}
			if len(f.variances) == 0 {
				f.variances = make([]varianceState, groupChunkGroups)
			}
			g.plain[i].variance = &f.variances[0]
			f.variances = f.variances[1:]
		}
	} else {
		if len(f.aggs) < n {
			f.aggs = make([]aggRuntime, n*groupChunkGroups)
		}
		g.aggs = f.aggs[:n:n]
		f.aggs = f.aggs[n:]
	}
	g.setIdx, g.groupValues, g.passthroughVals = si, gv, ptVals
	return g, nil
}

// advanceGroup runs the transitions of one input row.
func (o *aggregateOp) advanceGroup(gr *groupRuntime, slot TupleSlot) error {
	o.currentRowVersion++
	for i := range o.plan.Aggs {
		call := &o.plan.Aggs[i]
		// For user-defined aggregates with shared transition state, only the
		// "leader" (first call with this SharedStateSlot) calls sfunc. Followers
		// skip applyAgg — they will be synced from the leader's final state just
		// before finishAgg. M0097-0035.
		if call.SharedStateSlot >= 0 && call.UserAgg != nil && i > 0 {
			isFollower := false
			for j := 0; j < i; j++ {
				if o.plan.Aggs[j].SharedStateSlot == call.SharedStateSlot {
					isFollower = true
					break
				}
			}
			if isFollower {
				continue
			}
		}
		if err := o.applyAgg(&gr.aggs[i], call, slot, i); err != nil {
			return err
		}
	}
	return nil
}

// combineState adds src, a state of the kernel (aggJit) with only count and sum, numericSum
// or value, to that of aggregate i of the group.
func (o *aggregateOp) combineState(gr *groupRuntime, i int, src *aggRuntime) error {
	call := &o.plan.Aggs[i]
	if gr.plain == nil {
		dst := &gr.aggs[i]
		err := combineAggRuntime(*call, dst, src, o.ctx)
		dst.hasValue = true
		return err
	}
	var dst aggRuntime
	gr.plain[i].load(&dst)
	err := combineAggRuntime(*call, &dst, src, o.ctx)
	dst.hasValue = true
	gr.plain[i].store(&dst)
	return err
}
