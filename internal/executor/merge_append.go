package executor

import (
	"errors"
	"reflect"

	"github.com/goopg/goopg/internal/optimizer"
)

// Port of nodeMergeAppend.c. The plan of a Merge Append is a chain of UNION ALL
// links with MergeKeys; its topmost link merges the inputs of all of them.

// mergeInput is an input and its front row, with the values of the sort keys.
type mergeInput struct {
	op   Operator
	row  Row
	tid  queueTID // t_self, which the row keeps
	keys []Datum
}

// mergeHeap is MergeAppendState. The input whose row comes first is heap[0]; the order of
// rows with equal keys is that of binaryheap.c.
type mergeHeap struct {
	inputs []mergeInput
	heap   []int
	// due says that the row of heap[0] was returned: the input gives the next one when
	// it is needed, since its slot can be the row.
	due bool
}

// mergeInputsOf adds the inputs of the links from o on, without those that pruning
// excludes. The links are open.
func (o *setOp) mergeInputsOf(keys []optimizer.SortKey, out []mergeInput) []mergeInput {
	for side, op := range [2]Operator{o.left, o.right} {
		if side == 0 && o.leftDone || side == 1 && o.rightDone {
			continue
		}
		inner := op
		if w, ok := op.(*instrumentedOp); ok {
			inner = w.inner
		}
		if link, ok := inner.(*setOp); ok && link.mergesAll() && sameSortKeys(link.plan.MergeKeys, keys) {
			out = link.mergeInputsOf(keys, out)
			continue
		}
		out = append(out, mergeInput{op: op})
	}
	return out
}

func sameSortKeys(a, b []optimizer.SortKey) bool {
	return len(a) == len(b) && (&a[0] == &b[0] || reflect.DeepEqual(a, b))
}

// nextMerge is ExecMergeAppend.
func (o *setOp) nextMerge() (TupleSlot, error) {
	m := o.merge
	if m == nil {
		m = &mergeHeap{inputs: o.mergeInputsOf(o.plan.MergeKeys, nil)}
		o.merge = m
		for i := range m.inputs {
			ok, err := o.advance(&m.inputs[i])
			if err != nil {
				return nil, err
			}
			if ok {
				m.heap = append(m.heap, i)
			}
		}
		for i := (len(m.heap) - 2) / 2; i >= 0; i-- { // binaryheap_build
			o.siftDown(i)
		}
	} else if m.due {
		m.due = false
		ok, err := o.advance(&m.inputs[m.heap[0]])
		if err != nil {
			return nil, err
		}
		if !ok { // binaryheap_remove_first
			last := len(m.heap) - 1
			m.heap[0] = m.heap[last]
			m.heap = m.heap[:last]
		}
		o.siftDown(0)
	}
	if o.mergeErr != nil {
		return nil, o.mergeErr
	}
	if len(m.heap) == 0 {
		return nil, EOF
	}
	in := &m.inputs[m.heap[0]]
	m.due = true
	if o.mergeBorrow == mergeCopies {
		out := SlotFromRow(o.plan.Output(), in.row)
		in.tid.stamp(out)
		return out, nil
	}
	if o.mergeOut.schema == nil {
		o.mergeOut.schema = o.plan.Output()
	}
	o.mergeOut.row = in.row
	in.tid.stamp(&o.mergeOut)
	return &o.mergeOut, nil
}

// siftDown is sift_down.
func (o *setOp) siftDown(at int) {
	heap := o.merge.heap
	if at >= len(heap) {
		return
	}
	before := func(a, b int) bool { // the row of a sorts before that of b
		return mergeRecordKeysLess(o.ctx, &o.mergeRecords, o.plan.MergeKeys, o.mergeTextFlags(), o.merge.inputs[a].keys, o.merge.inputs[b].keys, &o.mergeErr)
	}
	node := heap[at]
	for {
		child := 2*at + 1
		if child+1 < len(heap) && before(heap[child+1], heap[child]) {
			child++
		}
		if child >= len(heap) || !before(heap[child], node) {
			break
		}
		heap[at], at = heap[child], child
	}
	heap[at] = node
}

// advance reads the next row of in and evaluates its keys, once. It is false at
// the end. The row is a copy unless mergeBorrow allows to keep the input's.
func (o *setOp) advance(in *mergeInput) (bool, error) {
	slot, err := in.op.Next()
	if err != nil {
		in.row = nil
		if errors.Is(err, EOF) {
			err = nil
		}
		return false, err
	}
	if o.mergeBorrow == mergeCopies {
		in.row = transferRowForQueue(slot)
	} else if in.row = slotRow(slot); o.mergeBorrow == mergeBorrowsRows && rowHasArena(in.row) {
		in.row = transferRowForQueue(slot)
	}
	// The keys are evaluated on the row that is kept, and live as long, with the tid
	// for a `ctid` key.
	view := &o.mergeKeySlot
	view.row, in.tid = in.row, slotQueueTID(slot)
	in.tid.stamp(view)
	if in.keys == nil {
		in.keys = make([]Datum, len(o.plan.MergeKeys))
	}
	for i := range o.plan.MergeKeys {
		if in.keys[i], err = evalSortKeyValueSlot(o.plan.MergeKeys[i].Expr, view, o.ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}
