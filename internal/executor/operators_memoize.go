package executor

// memoizeOp — bundle phase S7 (design doc
// docs/design/correlated-subquery-planning/05-memoize-operator.md §5).
//
// A parameterized result cache interposed between the NLI join driver
// and its inner index probe. Per outer row the driver calls
// BindOuter + Rescan; the op evaluates the probe-key expressions
// against the bound outer slot, and either serves a previously stored
// complete result set for that key or forwards the rescan to the child
// index scan, teeing rows into a new entry.
//
// State machine modeled on ExecMemoize
// (postgres/src/backend/executor/nodeMemoize.c:697):
//
//	lookup      first Next after Rescan probes the cache
//	serveCached key found complete → emit stored rows
//	fillCache   key absent → pull child, tee + emit; complete at EOF
//	            (or after the first row in SingleRow mode, :832)
//	passThrough entry abandoned (budget overflow) → stream uncached
//
// Complete entries only: a set is served only if the child ran to
// exhaustion for that key and every row was stored. Eviction is LRU
// via the shared kvcache library; an entry that cannot fit is
// abandoned, never partially served.
import (
	"fmt"
	"strconv"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/executor/kvcache"
	"github.com/goopg/goopg/internal/optimizer"
)

// MemoizeStats carries the per-node ANALYZE counters, PG's
// show_memoize_info line.
type MemoizeStats struct {
	Hits      int64
	Misses    int64
	Evictions int64
	Overflows int64
	MemPeak   int64 // bytes, as the cache counts them against its budget
	// Worker is the fan-out slot of a MemoizeWorkerStats entry; unused on
	// the leader's MemoizeStats entry.
	Worker int
}

func (s *MemoizeStats) String() string {
	return fmt.Sprintf("Hits: %d  Misses: %d  Evictions: %d  Overflows: %d  Memory Usage: %dkB",
		s.Hits, s.Misses, s.Evictions, s.Overflows, (s.MemPeak+1023)/1024)
}

// memoizeStat returns (lazily allocating) the stats block for m.
func (c *Context) memoizeStat(m *optimizer.Memoize) *MemoizeStats {
	if c == nil {
		return &MemoizeStats{}
	}
	if c.MemoizeStats == nil {
		c.MemoizeStats = make(map[*optimizer.Memoize]*MemoizeStats)
	}
	st, ok := c.MemoizeStats[m]
	if !ok {
		st = &MemoizeStats{}
		c.MemoizeStats[m] = st
	}
	return st
}

const (
	memoizeModeIdle = iota
	memoizeModeServe
	memoizeModeFill
	memoizeModePass
)

// memoEntryRowOverhead is the crude per-row byte-accounting constant
// (slice header + per-datum overhead); string payloads add their
// length. Accounting precision beyond keeping the cache bounded is a
// non-goal.
const memoEntryRowOverhead = 48

type memoizeOp struct {
	plan  *optimizer.Memoize
	child memoProbe
	ctx   *Context
	cache *kvcache.Cache
	stats *MemoizeStats

	outerSlot  SlotView
	outerWidth int

	mode      int
	served    []Row
	serveIdx  int
	keyBuf    []byte
	fillKey   string
	filling   []Row
	fillBytes int64
	emitMS    *MaterializedSlot
}

func newMemoizeOp(p *optimizer.Memoize, child memoProbe) *memoizeOp {
	return &memoizeOp{plan: p, child: child}
}

func (o *memoizeOp) Schema() optimizer.Schema { return o.child.Schema() }

// memoizeBudget is get_hash_memory_limit, which the planner counts with too
// (costMemoizeRescan). 0 is no limit. The planner's estimate of the entries does not
// limit the cache: if it is too low, the cache would evict what it needs next.
func memoizeBudget(ctx *Context) int64 {
	if ctx.limits().WorkMem <= 0 {
		return 0
	}
	return hashsize.HashMemLimit(ctx.limits().WorkMem, ctxHashMemMultiplier(ctx))
}

func (o *memoizeOp) openPrep(ctx *Context) error {
	o.ctx = ctx
	o.stats = ctx.memoizeStat(o.plan)
	budget := memoizeBudget(ctx)
	o.cache = kvcache.New(budget)
	o.emitMS = SlotFromRow(o.child.Schema(), nil)
	o.mode = memoizeModeIdle
	return o.child.openPrep(ctx)
}

func (o *memoizeOp) BindOuter(slot SlotView, outerWidth int) {
	o.outerSlot = slot
	o.outerWidth = outerWidth
	o.child.BindOuter(slot, outerWidth)
}

// keyExprs returns the live probe-key expressions from the CHILD's
// IndexScan plan node, not the Memoize node's KeyExprs snapshot.
// Pipeline stages after walkRewriteNLI (remap walkers,
// lowerSubPlanParams) may replace exprs through *Expr pointers; the
// child's Key/Keys are what the probe actually binds, so keying the
// cache on them is correct by construction even if the snapshot went
// stale. KeyExprs stays authoritative only for EXPLAIN and the attach
// gate.
func (o *memoizeOp) keyExprs() []optimizer.Expr {
	if keys := o.child.probeKeys(); len(keys) > 0 {
		return keys
	}
	return o.plan.KeyExprs
}

// memoRowBytes is what a cached row counts for, without its overhead.
func memoRowBytes(row Row) int64 {
	return 16*int64(len(row)) + estimatedRowBytes(row) - hashsize.DatumBytes*int64(len(row))
}

// probeKey renders the cache key for the currently bound outer row, in keyBuf:
// datumKey of each key expression after its length. NULL datums render
// distinctly inside datumKey, so a NULL parameter is a valid key (the
// probe legitimately caches its — empty — result).
func (o *memoizeOp) probeKey() ([]byte, error) {
	keys := o.keyExprs()
	if len(keys) == 1 {
		v, err := evalExprSlot(keys[0], o.outerSlot, o.ctx)
		if err != nil {
			return nil, err
		}
		o.keyBuf = appendDatumKey(o.keyBuf[:0], v)
		return o.keyBuf, nil
	}
	b := o.keyBuf[:0]
	for _, ke := range keys {
		v, err := evalExprSlot(ke, o.outerSlot, o.ctx)
		if err != nil {
			return nil, err
		}
		k := datumKey(v)
		b = strconv.AppendInt(b, int64(len(k)), 10)
		b = append(append(b, ':'), k...)
	}
	o.keyBuf = b
	return b, nil
}

func (o *memoizeOp) Rescan(outerSlot SlotView, outerWidth int) error {
	o.outerSlot = outerSlot
	o.outerWidth = outerWidth
	key, err := o.probeKey()
	if err != nil {
		return err
	}
	if v, ok := o.cache.GetBytes(key); ok {
		o.stats.Hits++
		o.served = v.([]Row)
		o.serveIdx = 0
		o.mode = memoizeModeServe
		return nil
	}
	o.stats.Misses++
	o.fillKey = string(key)
	o.filling = o.filling[:0]
	o.fillBytes = 0
	o.mode = memoizeModeFill
	return o.child.Rescan(outerSlot, outerWidth)
}

// storeFilling completes the current entry and publishes it. Eviction
// bookkeeping rides the cache's own counter.
func (o *memoizeOp) storeFilling() {
	rows := make([]Row, len(o.filling))
	copy(rows, o.filling)
	before := o.cache.Evictions()
	o.cache.Put(o.fillKey, rows, o.fillBytes+memoEntryRowOverhead)
	o.stats.Evictions += o.cache.Evictions() - before
	o.stats.MemPeak = max(o.stats.MemPeak, o.cache.Bytes())
	if _, ok := o.cache.Get(o.fillKey); !ok {
		// Oversize entry was refused by the budget — that is the
		// abandon case (served correctly, not cached).
		o.stats.Overflows++
	}
	o.filling = o.filling[:0]
}

func (o *memoizeOp) Next() (TupleSlot, error) {
	switch o.mode {
	case memoizeModeServe:
		if o.serveIdx >= len(o.served) {
			return nil, EOF
		}
		o.emitMS.row = o.served[o.serveIdx]
		o.serveIdx++
		return o.emitMS, nil
	case memoizeModeFill, memoizeModePass:
		slot, err := o.child.Next()
		if err == EOF {
			if o.mode == memoizeModeFill {
				o.storeFilling()
			}
			o.mode = memoizeModeIdle
			return nil, EOF
		}
		if err != nil {
			return nil, err
		}
		if o.mode == memoizeModeFill {
			// Deep-copy and materialize: the child's slot row may be
			// arena-backed and invalidated by its next page
			// (M0073-0004 retention contract — same rule as hash-join
			// build sides and group keys).
			src := slotToRow(slot)
			cp := make(Row, len(src))
			for i, d := range src {
				cp[i] = d.MaterializeArena()
			}
			o.filling = append(o.filling, cp)
			o.fillBytes += memoEntryRowOverhead + memoRowBytes(cp)
			if lim := o.cache.BudgetLimit(); lim > 0 && o.fillBytes > lim {
				// The entry alone exceeds the whole budget: abandon it
				// and stream the rest uncached (PG's overflow
				// behavior — never a partial entry).
				o.filling = o.filling[:0]
				o.fillBytes = 0
				o.stats.Overflows++
				o.mode = memoizeModePass
			} else if o.plan.SingleRow {
				// Unique probe: at most one row per key — complete
				// immediately (nodeMemoize.c:832) so even a partial
				// drain by the parent caches a servable entry.
				o.storeFilling()
				o.mode = memoizeModePass
			}
		}
		return slot, nil
	default:
		return nil, EOF
	}
}

func (o *memoizeOp) Close() error {
	if o.cache != nil {
		o.cache.Clear()
	}
	o.served = nil
	o.filling = nil
	o.mode = memoizeModeIdle
	return o.child.Close()
}

// memoProbe is the parameterised probe a Memoize caches: an index scan or,
// since M0146-0005bq, an index-only scan (PG's `Memoize -> Index Only Scan`).
type memoProbe interface {
	Schema() optimizer.Schema
	openPrep(ctx *Context) error
	BindOuter(slot SlotView, outerWidth int)
	Rescan(outerSlot SlotView, outerWidth int) error
	Next() (TupleSlot, error)
	Close() error
	// probeKeys is the probe's bound equality keys, in binding order.
	probeKeys() []optimizer.Expr
}

func (o *indexScanOp) probeKeys() []optimizer.Expr {
	if len(o.plan.SAOPKeys) > 0 {
		return keysAroundArray(o.plan.RangePrefix, o.plan.SAOPTail)
	}
	if len(o.plan.RangePrefix) > 0 {
		return o.plan.RangePrefix
	}
	return probeKeyList(o.plan.Key, o.plan.Keys)
}

func (o *indexOnlyScanOp) probeKeys() []optimizer.Expr {
	if len(o.plan.SAOPKeys) > 0 {
		return keysAroundArray(o.plan.Keys, o.plan.SAOPTail)
	}
	return probeKeyList(o.plan.Key, o.plan.Keys)
}

// keysAroundArray are the equality keys before and behind the array of a probe; the
// values of the arrays are the same for every outer row.
func keysAroundArray(prefix []optimizer.Expr, tail []optimizer.SAOPTailKey) []optimizer.Expr {
	out := append([]optimizer.Expr(nil), prefix...)
	for _, t := range tail {
		if !t.Array {
			out = append(out, t.Keys...)
		}
	}
	return out
}

func probeKeyList(key optimizer.Expr, keys []optimizer.Expr) []optimizer.Expr {
	if len(keys) > 0 {
		return keys
	}
	if key != nil {
		return []optimizer.Expr{key}
	}
	return nil
}
