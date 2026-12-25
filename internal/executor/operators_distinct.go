package executor

// operators_distinct.go — distinctOp implements SELECT DISTINCT row deduplication.
// M0097-0005.

import (
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// distinctOp removes duplicate rows by hashing, as the HashAggregate that PostgreSQL
// has for DISTINCT, UNION and the unique inner side of a semi join. M0097-0005.
type distinctOp struct {
	plan   optimizer.Node
	child  Operator
	schema optimizer.Schema
	agg    *aggregateOp // without aggregates; nil if there is no column to compare
	// order says where in the keys and then the other columns of a group each column
	// of the row is; nil if they are in the order of the row.
	order []int
	// unordered skips the output sort: the consumer is a hashed aggregate
	// whose result does not depend on input order (markDistinctUnordered).
	unordered bool
	done      bool // of a row without columns
	slot      MaterializedSlot
}

// newDistinctOp compares all columns but the resjunk ones: the ctid of a rowmark
// would make every row distinct. M0143-0009.
func newDistinctOp(p *optimizer.Distinct, child Operator) *distinctOp {
	var keys []int
	for i, c := range p.Output() {
		if !c.Resjunk {
			keys = append(keys, i)
		}
	}
	return newHashedDistinct(p, keys, child)
}

func newHashedDistinct(p optimizer.Node, keys []int, child Operator) *distinctOp {
	o := &distinctOp{plan: p, child: child, schema: p.Output()}
	if len(keys) == 0 {
		return o
	}
	grouping := optimizer.DistinctAggregate(p, keys)
	o.agg = newAggregateOp(grouping, child)
	o.agg.retainOwned = true
	// A char(20) 'x' and a char(5) 'x' are one row. M0146.
	o.agg.gkForms = schemaKeyForms(grouping.Output()[:len(keys)])
	at := make([]int, len(o.schema))
	for i := range at {
		at[i] = -1
	}
	for i, k := range keys {
		at[k] = i
	}
	next := len(keys)
	for i := range at {
		if at[i] < 0 {
			at[i] = next
			next++
		}
		if at[i] != i {
			o.order = at
		}
	}
	return o
}

func (o *distinctOp) Schema() optimizer.Schema { return o.schema }

func (o *distinctOp) Open(ctx *Context) error {
	o.done = false
	o.slot.schema = o.schema
	if o.agg != nil {
		o.agg.ctx = ctx
		o.agg.closeHashed()
	}
	if err := o.child.Open(ctx); err != nil || o.agg == nil {
		return err
	}
	o.agg.compileAggExprs()
	h := newHashAgg(o.agg, ctx, o.plan)
	o.agg.hashed = h
	if err := h.fill(o.child.Next); err != nil {
		return err
	}
	if !o.unordered && len(h.pending) == 0 {
		o.sort(ctx, h.founded)
	}
	return nil
}

// sort brings the rows in the order that PostgreSQL's sort-based DISTINCT has, with
// NULLs last. Nobody may rely on it: PostgreSQL returns a hash table as it is, and so
// does distinctOp when the groups did not fit in memory.
func (o *distinctOp) sort(ctx *Context, groups []*groupRuntime) {
	text := characterStringSchemaCols(o.agg.schema)
	sort.Slice(groups, func(i, j int) bool {
		ri, rj := groups[i].groupValues, groups[j].groupValues
		for col := range ri {
			a, b := ri[col], rj[col]
			if a.IsNull() && b.IsNull() {
				continue
			}
			if a.IsNull() {
				return false
			}
			if b.IsNull() {
				return true
			}
			a, b = o.agg.gkForms.of(ctx, col, a), o.agg.gkForms.of(ctx, col, b)
			cmp, err := compareDatumPlain(a, b, 0, col < len(text) && text[col])
			if err != nil || cmp == 0 {
				continue
			}
			return cmp < 0
		}
		return false
	})
}

func (o *distinctOp) Next() (TupleSlot, error) {
	if o.agg == nil {
		if o.done {
			return nil, EOF
		}
		o.done = true
		return o.child.Next()
	}
	if o.agg.hashed == nil {
		return nil, EOF
	}
	gr, err := o.agg.hashed.nextGroup()
	if err != nil {
		return nil, err
	}
	row := gr.groupValues
	if o.order != nil {
		row = make(Row, len(o.order))
		for i, at := range o.order {
			if at < len(gr.groupValues) {
				row[i] = gr.groupValues[at]
			} else {
				row[i] = gr.passthroughVals[at-len(gr.groupValues)]
			}
		}
	} else if len(gr.passthroughVals) > 0 {
		row = append(row[:len(row):len(row)], gr.passthroughVals...)
	}
	o.slot.row = row
	return &o.slot, nil
}

func (o *distinctOp) Close() error {
	if o.agg != nil {
		o.agg.closeHashed()
	}
	return o.child.Close()
}

// distinctOnOp implements SELECT DISTINCT ON (key,...) by reading sorted input
// and emitting only the first row per distinct key combination.
// The child must be pre-sorted so rows with equal keys are contiguous.
type distinctOnOp struct {
	plan    *optimizer.DistinctOn
	child   Operator
	ctx     *Context
	schema  optimizer.Schema
	prevKey string
	started bool
	// forms are those of the DISTINCT ON keys. Equal keys are adjacent
	// because the child's sort uses the same (evalSortKeyValue).
	forms keyForms
	// keyBuf is Next's reused key buffer (appendDistinctOnKey).
	keyBuf []byte
}

// appendDistinctOnKey appends row's DISTINCT ON key to buf: for each key
// column, datumKey of its value — in the form that o.forms says — then a NUL. These are the bytes Next built by
// concatenating one datumKey string per column for every input row; the
// buffer is reused and compared or looked up without allocating, so only a
// row that starts a new key allocates its string (M0122-0012 slice 60,
// TPC-DS Q87's three DISTINCTs).
func (o *distinctOnOp) appendDistinctOnKey(buf []byte, row Row) []byte {
	for ki, idx := range o.plan.KeyCols {
		if idx < 0 || idx >= len(row) {
			continue
		}
		v := row[idx]
		if ki < len(o.forms) {
			buf = appendDatumKey(buf, o.forms.of(o.ctx, ki, v))
		} else {
			buf = appendDatumKey(buf, v)
		}
		buf = append(buf, 0)
	}
	return buf
}

func newDistinctOnOp(p *optimizer.DistinctOn, child Operator) *distinctOnOp {
	var forms keyForms
	if all := schemaKeyForms(child.Schema()); all != nil {
		forms = make(keyForms, len(p.KeyCols))
		for i, idx := range p.KeyCols {
			if idx >= 0 && idx < len(all) {
				forms[i] = all[idx]
			}
		}
	}
	return &distinctOnOp{plan: p, child: child, schema: p.Output(), forms: forms}
}

func (o *distinctOnOp) Schema() optimizer.Schema { return o.schema }

func (o *distinctOnOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.started = false
	o.prevKey = ""
	return o.child.Open(ctx)
}

func (o *distinctOnOp) Next() (TupleSlot, error) {
	for {
		slot, err := o.child.Next()
		if err != nil {
			return nil, err
		}
		if slot == nil {
			continue
		}
		row := slot.Row()
		// The key of the DISTINCT ON columns, in the reused buffer.
		o.keyBuf = o.appendDistinctOnKey(o.keyBuf[:0], row)
		if !o.started || string(o.keyBuf) != o.prevKey {
			o.started = true
			o.prevKey = string(o.keyBuf)
			return SlotFromRow(o.schema, cloneRow(row)), nil
		}
		// Duplicate key: skip this row.
	}
}

func (o *distinctOnOp) Close() error { return o.child.Close() }

// aggregateIgnoresInputOrder reports whether p's result is the same for every
// order of its input rows: a hashed (or ungrouped) aggregate whose every
// aggregate is count, min, max, or sum / avg over a non-float input. Float
// sums and averages round differently in different orders, and the
// collecting aggregates (array_agg, string_agg, ...) and user-defined ones
// keep their input order, so any of those keeps the input as it is.
func aggregateIgnoresInputOrder(p *optimizer.Aggregate) bool {
	if p.Strategy != optimizer.AggStrategyHashed || p.Mode == optimizer.AggModeFinal || p.GroupingSets != nil {
		return false
	}
	for i := range p.Aggs {
		a := &p.Aggs[i]
		if len(a.OrderBy) > 0 || a.WithinGroup {
			return false
		}
		switch strings.ToLower(a.Name) {
		case "count", "min", "max":
		case "sum", "avg":
			switch a.InputType.Name {
			case "float4", "float8", "real", "double precision", "":
				return false
			}
		default:
			return false
		}
	}
	return true
}

// markDistinctUnordered tells a hashed DISTINCT feeding op — directly or
// through projections — that its consumer ignores row order, so it may emit
// its rows in first-seen order instead of sorting them (M0122-0012 slice 69).
// PostgreSQL's HashAggregate DISTINCT emits hash-table order and never sorts;
// goopg's sort exists only to make an unordered DISTINCT's own output
// deterministic, which no order-insensitive consumer can observe. TPC-DS
// Q75's UNION de-duplication sorted ~485 K rows that a sum() HashAggregate
// then regrouped.
func markDistinctUnordered(op Operator) {
	for op != nil {
		switch o := op.(type) {
		case *distinctOp:
			o.unordered = true
			return
		case *projectOp:
			op = o.child
		case *instrumentedOp:
			op = o.inner
		default:
			return
		}
	}
}
