package executor

import (
	"strconv"

	"github.com/goopg/goopg/internal/executor/kvcache"
	"github.com/goopg/goopg/internal/optimizer"
)

// memoizeScanOp is the Memoize node as the inner side of a lateral join. The join
// opens it once for each outer row, with that row in ctx.OuterRows, and closes it
// at the end only, so the cache lives as long as one run of the join. Every other
// parameter of the inner side, a row further out, is constant in that time:
// ExecReScanMemoize purges the cache when such a parameter changes.
//
// memoizeOp is the same for the index probe of a NestedLoopIndexJoin.
type memoizeScanOp struct {
	plan  *optimizer.Memoize
	child Operator
	ctx   *Context
	cache *kvcache.Cache
	stats *MemoizeStats
	emit  *MaterializedSlot

	// keepChild: a foreign scan is opened again without a Close
	// (ExecReScanForeignScan).
	keepChild, childOpen bool

	mode  int
	key   string
	rows  []Row // what is served, or what the entry has so far
	next  int
	bytes int64
}

func newMemoizeScanOp(p *optimizer.Memoize, child Operator) *memoizeScanOp {
	return &memoizeScanOp{plan: p, child: child, keepChild: scansForeignTable(p.Child)}
}

func (o *memoizeScanOp) Schema() optimizer.Schema { return o.child.Schema() }

func (o *memoizeScanOp) Open(ctx *Context) error {
	if o.cache == nil || o.ctx != ctx {
		o.ctx = ctx
		o.stats = ctx.memoizeStat(o.plan)
		o.cache = kvcache.New(memoizeBudget(ctx))
		o.emit = SlotFromRow(o.child.Schema(), nil)
	}
	o.mode, o.rows, o.next, o.bytes = memoizeModeIdle, nil, 0, 0
	cacheable, err := o.setKey()
	if err != nil {
		return err
	}
	if cacheable {
		if v, ok := o.cache.Get(o.key); ok {
			o.stats.Hits++
			o.rows, o.mode = v.([]Row), memoizeModeServe
			return nil
		}
	}
	o.stats.Misses++
	if err := o.closeChild(o.keepChild); err != nil {
		return err
	}
	o.childOpen = true
	if err := o.child.Open(ctx); err != nil {
		return err
	}
	o.mode = memoizeModeFill
	if !cacheable {
		o.mode = memoizeModePass
	}
	return nil
}

// setKey evaluates the keys. It reports false for a value that datumKey does not
// tell from others, one that is still in the TOAST table.
func (o *memoizeScanOp) setKey() (bool, error) {
	var b []byte
	for _, e := range o.plan.KeyExprs {
		v, err := evalExprSlot(e, nil, o.ctx)
		if err != nil {
			return false, err
		}
		if v.Kind == KindToastPointer {
			return false, nil
		}
		k := datumKey(v)
		if o.plan.Binary && v.Kind == KindNumeric {
			// Equal numbers that a function can tell apart.
			k += "/" + strconv.Itoa(int(v.Scale)) + "/" + strconv.Itoa(int(v.Flags&(flagNegativeZero|flagFloatExp)))
		}
		b = strconv.AppendInt(b, int64(len(k)), 10)
		b = append(append(b, ':'), k...)
	}
	o.key = string(b)
	return true, nil
}

func (o *memoizeScanOp) Next() (TupleSlot, error) {
	switch o.mode {
	case memoizeModeServe:
		if o.next >= len(o.rows) {
			return nil, EOF
		}
		o.emit.row = o.rows[o.next]
		o.next++
		return o.emit, nil
	case memoizeModeFill, memoizeModePass:
	default:
		return nil, EOF
	}
	slot, err := o.child.Next()
	if err == EOF {
		if o.mode == memoizeModeFill {
			o.store()
		}
		o.mode = memoizeModeIdle
		return nil, EOF
	}
	if err != nil || o.mode == memoizeModePass {
		return slot, err
	}
	src := slotToRow(slot)
	row := make(Row, len(src))
	o.bytes += memoEntryRowOverhead
	for i, d := range src {
		row[i] = d.MaterializeArena()
		o.bytes += 16 + int64(len(datumKey(row[i])))
	}
	o.rows = append(o.rows, row)
	switch limit := o.cache.BudgetLimit(); {
	case limit > 0 && o.bytes > limit:
		o.stats.Overflows++
		o.rows, o.mode = nil, memoizeModePass
	case o.plan.SingleRow:
		o.store()
		o.mode = memoizeModePass
	}
	return slot, nil
}

// store makes the rows read a complete entry.
func (o *memoizeScanOp) store() {
	before := o.cache.Evictions()
	o.cache.Put(o.key, o.rows, o.bytes+memoEntryRowOverhead+int64(len(o.key)))
	o.stats.Evictions += o.cache.Evictions() - before
	o.stats.MemPeak = max(o.stats.MemPeak, o.cache.Bytes())
	if _, ok := o.cache.Get(o.key); !ok {
		o.stats.Overflows++
	}
	o.rows = nil
}

func (o *memoizeScanOp) closeChild(keep bool) error {
	if !o.childOpen || keep {
		return nil
	}
	o.childOpen = false
	return o.child.Close()
}

func (o *memoizeScanOp) Close() error {
	o.cache, o.rows, o.mode = nil, nil, memoizeModeIdle
	return o.closeChild(false)
}

func isMemoize(n optimizer.Node) bool {
	_, ok := n.(*optimizer.Memoize)
	return ok
}
