package executor

import (
	"errors"
	"sync/atomic"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// setOp executes SQL set operations (UNION / INTERSECT / EXCEPT).
//
// UNION ALL is streamed: the left child is drained, then the right, so the
// per-row currentTID provider keeps working for partition/inheritance scans
// under SELECT … FOR UPDATE (M0100-0005). INTERSECT and EXCEPT are nodeSetOp.c, hashed
// or sorted. M0097-0024. A UNION (DISTINCT) is a distinctOp above.
type setOp struct {
	plan  *optimizer.SetOp
	left  Operator
	right Operator

	// pruning is shared by the links of an Append whose members are partitions,
	// and tables has the partition on each side of this one, 0 for a link.
	pruning [2]*appendPruning
	// starts is, at the top of the Append, what its Open evaluates.
	starts []*appendPruning
	tables  [2]uint32

	// streaming is true only for UNION ALL.
	streaming bool
	leftDone  bool
	rightDone bool
	opened    bool

	// claimLeft / claimRight (M0140-0006c-3) are PG's `pa_finished` on a
	// non-partial Append subplan (nodeAppend.c): wired by attachAll's
	// *setOp arm to the shared claimedWhole flag on the branch's leaf
	// claim set when — and only when — the plan marks that branch
	// claimed-whole (SetOp.LeftNonPartial/RightNonPartial). Every
	// participant's private *setOp points at the SAME shared flag, so the
	// CAS in nextStreaming decides which single participant drains its
	// private copy of the branch whole; losers treat it as exhausted.
	// nil for a partial branch (the ordinary per-block claim sets on
	// setOpLeft/setOpRight drive those) and everywhere outside a Gather.
	claimLeft  *atomic.Bool
	claimRight *atomic.Bool
	// leftClaimed / rightClaimed remember a won CAS so later Next calls
	// drain without re-claiming — CAS(true→true) would lose against
	// itself. They are NOT reset by Open: a worker that won keeps its
	// claim across a re-open (the shared flag stays true either way, and
	// only the winner may re-emit the branch), while a loser that
	// re-opens simply loses the CAS again.
	leftClaimed  bool
	rightClaimed bool

	// groups is the hash table of the hashed form, and next the group to return.
	groups []setOpGroup
	next   int

	// M0141-S2b-4c: ordered merge (plan.MergeKeys). Each side's front row
	// and its evaluated keys, and whether the side is exhausted.
	mergeCur [2]Row
	// mergeTID is each front row's input-slot tid: the emitted row carries
	// it, as a Merge Append's child tuple keeps its t_self, so a `ctid`
	// read above the merge is the row's own (M0148-0001c3a10: the
	// partition Merge Append returned NULL ctids).
	mergeTID [2]queueTID
	mergeKeys [2][]Datum
	mergeLive [2]bool
	mergeInit bool
	mergeErr  error
	// mergeKeyText is sortKeyTextFlags(plan.MergeKeys), built on first use
	// (mergeKeysLess's string arm).
	mergeKeyText []bool
	mergeRecords recordKeys
	// mergeKeySlot presents a transferred row and its input slot's tid to
	// the merge-key evaluation (M0146-0052); scratch, reused per row.
	mergeKeySlot MaterializedSlot
	// mergeBorrow is how nextMerge may hold the front rows. By default they are
	// copies. Otherwise they are the children's own, which stay until the child is asked
	// again: the side of the row that was returned (mergeDue) advances in the next call,
	// as in ExecMergeAppend.
	mergeBorrow mergeBorrow
	mergeDue    int // -1 for none
	mergeOut    MaterializedSlot
	ctx          *Context

	// sorted is the SETOP_SORTED form of INTERSECT / EXCEPT (M0146-0005q):
	// both inputs arrive sorted on plan.MergeKeys and are merged group by
	// group.
	sorted bool
	// pendingN is how often the present group's row pendingRow is still to return.
	pendingRow Row
	pendingN   int
}

type mergeBorrow uint8

const (
	mergeCopies       mergeBorrow = iota
	mergeBorrowsRows              // the consumer keeps no row, but values
	mergeBorrowsCells             // it keeps neither
)

func (o *setOp) mergesAll() bool { return o.streaming && len(o.plan.MergeKeys) > 0 }

func newSetOp(p *optimizer.SetOp, left, right Operator) *setOp {
	return &setOp{
		plan:      p,
		left:      left,
		right:     right,
		streaming: p.All && p.Op == parser.SetOpUnion,
	}
}

func (o *setOp) Schema() optimizer.Schema {
	return o.plan.Output()
}

func (o *setOp) Open(ctx *Context) error {
	// Reset buffered state so the operator can be re-opened (e.g. as a
	// recursive member of WITH RECURSIVE that is opened every iteration).
	o.groups, o.next, o.pendingN = nil, 0, 0
	o.mergeInit, o.mergeErr, o.mergeDue = false, nil, -1
	for _, p := range o.starts {
		p.start(ctx)
	}
	o.leftDone = o.pruning[0].excludes(o.tables[0])
	o.rightDone = o.pruning[1].excludes(o.tables[1])

	if !o.leftDone {
		if err := o.left.Open(ctx); err != nil {
			return err
		}
	}
	// Without a row on the left an INTERSECT or EXCEPT does not need the right input.
	if o.streaming && !o.rightDone {
		if err := o.right.Open(ctx); err != nil {
			o.left.Close()
			return err
		}
	}
	o.opened = true
	o.ctx = ctx
	if o.streaming {
		return nil
	}
	o.sorted = len(o.plan.MergeKeys) > 0 &&
		(o.plan.Op == parser.SetOpIntersect || o.plan.Op == parser.SetOpExcept)
	if o.sorted {
		return nil
	}
	return o.fillGroups()
}

func (o *setOp) Close() error {
	var lErr, rErr error
	if o.left != nil {
		lErr = o.left.Close()
	}
	if o.right != nil {
		rErr = o.right.Close()
	}
	o.groups = nil
	if lErr != nil {
		return lErr
	}
	return rErr
}

func (o *setOp) Next() (TupleSlot, error) {
	if o.mergesAll() {
		return o.nextMerge()
	}
	if o.streaming {
		return o.nextStreaming()
	}
	if o.sorted {
		return o.nextSorted()
	}
	for o.pendingN == 0 {
		if o.next == len(o.groups) {
			return nil, EOF
		}
		g := o.groups[o.next]
		o.groups[o.next].row = nil
		o.next++
		o.pendingRow, o.pendingN = g.row, o.outputs(g)
	}
	o.pendingN--
	return SlotFromRow(o.plan.Output(), o.pendingRow), nil
}

// nextStreaming yields the left child to exhaustion, then the right child
// (UNION ALL).
// nextMerge is nodeMergeAppend.c's ExecMergeAppend for two inputs, each
// already sorted on plan.MergeKeys: emit whichever front row sorts first.
// A left-deep chain of these links is an n-way merge, and it stays sorted
// because a merge of sorted streams is sorted. The comparator is
// mergeKeysLess, the rule gatherMergeOp and sortOp share, so the inputs'
// Sorts and this merge cannot disagree about NULL placement or direction.
func (o *setOp) nextMerge() (TupleSlot, error) {
	if !o.mergeInit {
		o.mergeInit = true
		for side, done := range [2]bool{o.leftDone, o.rightDone} {
			o.mergeLive[side] = false
			if done {
				continue
			}
			if err := o.mergeAdvance(side); err != nil {
				return nil, err
			}
		}
	}
	if o.mergeDue >= 0 {
		side := o.mergeDue
		o.mergeDue = -1
		if err := o.mergeAdvance(side); err != nil {
			return nil, err
		}
	}
	pick := -1
	switch {
	case o.mergeLive[0] && o.mergeLive[1]:
		pick = 0
		if mergeRecordKeysLess(o.ctx, &o.mergeRecords, o.plan.MergeKeys, o.mergeTextFlags(), o.mergeKeys[1], o.mergeKeys[0], &o.mergeErr) {
			pick = 1
		}
		if o.mergeErr != nil {
			return nil, o.mergeErr
		}
	case o.mergeLive[0]:
		pick = 0
	case o.mergeLive[1]:
		pick = 1
	default:
		return nil, EOF
	}
	row, tid := o.mergeCur[pick], o.mergeTID[pick]
	if o.mergeBorrow != mergeCopies {
		o.mergeDue = pick
		if o.mergeOut.schema == nil {
			o.mergeOut.schema = o.plan.Output()
		}
		o.mergeOut.row = row
		tid.stamp(&o.mergeOut)
		return &o.mergeOut, nil
	}
	if err := o.mergeAdvance(pick); err != nil {
		return nil, err
	}
	out := SlotFromRow(o.plan.Output(), row)
	tid.stamp(out)
	return out, nil
}

// mergeAdvance pulls side's next row, copying it out of the child's reused
// slot (it must survive until it is emitted, possibly several Next calls
// later) unless mergeBorrow allows to keep it, and evaluating its merge keys once.
func (o *setOp) mergeAdvance(side int) error {
	in := o.left
	if side == 1 {
		in = o.right
	}
	slot, err := in.Next()
	if errors.Is(err, EOF) {
		o.mergeLive[side] = false
		o.mergeCur[side] = nil
		return nil
	}
	if err != nil {
		return err
	}
	// A row of a merge below is a copy that nobody else keeps.
	var row Row
	if below, ok := in.(*setOp); ok && below.mergesAll() || o.mergeBorrow != mergeCopies {
		row = slotRow(slot)
	} else {
		row = transferRowForQueue(slot)
	}
	if o.mergeBorrow == mergeBorrowsRows && rowHasArena(row) {
		row = transferRowForQueue(slot)
	}
	// The keys are evaluated on the row that is kept, and live as long — presented with the input
	// slot's carried tid, so a `ctid` key does not read NULL (M0146-0052).
	keyView := &o.mergeKeySlot
	keyView.row = row
	o.mergeTID[side] = slotQueueTID(slot)
	o.mergeTID[side].stamp(keyView)
	var keys []Datum
	if o.streaming { // nextSorted holds on to the keys of a group
		keys = o.mergeKeys[side]
	}
	if keys == nil {
		keys = make([]Datum, len(o.plan.MergeKeys))
	}
	for i, k := range o.plan.MergeKeys {
		v, kerr := evalSortKeyValueSlot(k.Expr, keyView, o.ctx)
		if kerr != nil {
			return kerr
		}
		keys[i] = v
	}
	o.mergeCur[side], o.mergeKeys[side], o.mergeLive[side] = row, keys, true
	return nil
}

func (o *setOp) nextStreaming() (TupleSlot, error) {
	if !o.leftDone {
		// M0140-0006c-3: a claimed-whole branch is drained by exactly ONE
		// participant. The first Next on the branch CASes the shared
		// pa_finished-style flag — the winner drains its private copy
		// serially, every loser marks the branch done and moves on,
		// closing its (opened but never-to-be-read) copy exactly as the
		// EOF path does. The claim is demand-driven at first touch, not at
		// Open: a participant still draining the other branch must not
		// hold this one's claim, matching nodeAppend's claim-on-select.
		if o.claimLeft != nil && !o.leftClaimed {
			if o.claimLeft.CompareAndSwap(false, true) {
				o.leftClaimed = true
			} else {
				o.leftDone = true
				o.left.Close()
			}
		}
	}
	if !o.leftDone {
		slot, err := o.left.Next()
		if err == EOF {
			o.leftDone = true
			if err := closeDrained(o.left); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		} else {
			return slot, nil
		}
	}
	if !o.rightDone {
		if o.claimRight != nil && !o.rightClaimed {
			if o.claimRight.CompareAndSwap(false, true) {
				o.rightClaimed = true
			} else {
				o.rightDone = true
				o.right.Close()
			}
		}
	}
	if !o.rightDone {
		slot, err := o.right.Next()
		if err == EOF {
			o.rightDone = true
			if err := closeDrained(o.right); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		} else {
			return slot, nil
		}
	}
	return nil, EOF
}

// closeDrained frees what a branch without further rows holds. A remote cursor
// stays until the end of the statement, as in ExecEndAppend. An Append of more than
// two members is a chain, and its lower links have freed their branches.
func closeDrained(op Operator) error {
	if rescansItself(op) {
		return nil
	}
	if s, ok := belowFilters(op).(*setOp); ok && s.streaming && !s.mergesAll() {
		return nil
	}
	return op.Close()
}

// setOpGroup is a distinct row of the left input and how often each input has it.
type setOpGroup struct {
	row         Row
	left, right int
}

// outputs is set_output_count: how often the set operation returns the row of g.
func (o *setOp) outputs(g setOpGroup) int {
	switch {
	case o.plan.Op == parser.SetOpIntersect && o.plan.All:
		return min(g.left, g.right)
	case o.plan.Op == parser.SetOpIntersect:
		return min(g.left, g.right, 1)
	case o.plan.All:
		return max(g.left-g.right, 0)
	case g.right == 0:
		return 1
	}
	return 0
}

// fillGroups is setop_fill_hash_table. The table has only rows of the left input, and
// keeps them in memory: the planner takes the sorted form if they do not look like
// they fit (setOpHashDisabled).
func (o *setOp) fillGroups() error {
	out := o.plan.Output()
	forms := func(in optimizer.Schema) keyForms {
		f := schemaKeyForms(out)
		for i, g := range schemaKeyForms(in) {
			if f == nil {
				f = make(keyForms, len(in))
			}
			if i < len(f) && g != (keyForm{}) {
				f[i] = g
			}
		}
		return f
	}
	index := make(map[string]int)
	var key []byte
	count := func(in Operator, forms keyForms, found func(slot TupleSlot)) error {
		for {
			slot, err := in.Next()
			if err == EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if o.ctx != nil && o.ctx.Ctx != nil {
				if err := o.ctx.Ctx.Err(); err != nil {
					return statementCanceled(err)
				}
			}
			key = appendRowKeyTrimmed(o.ctx, key[:0], slotRow(slot), nil, forms)
			found(slot)
		}
	}
	err := count(o.left, forms(o.left.Schema()), func(slot TupleSlot) {
		i, ok := index[string(key)]
		if !ok {
			i = len(o.groups)
			index[string(key)] = i
			o.groups = append(o.groups, setOpGroup{row: cloneRowOwned(slotRow(slot))})
		}
		o.groups[i].left++
	})
	if err != nil || len(o.groups) == 0 {
		return err
	}
	if err := o.right.Open(o.ctx); err != nil {
		return err
	}
	return count(o.right, forms(o.right.Schema()), func(TupleSlot) {
		if i, ok := index[string(key)]; ok {
			o.groups[i].right++
		}
	})
}

// currentTID implements currentTIDProvider for partition UNION ALL scans
// (M0100-0005 follow-up). Only meaningful while streaming; INTERSECT and EXCEPT
// do not participate in row locking.
func (o *setOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	if !o.streaming {
		return storage.RelFileNode{}, storage.ItemPointer{}, false
	}
	var active Operator
	if !o.leftDone {
		active = o.left
	} else {
		active = o.right
	}
	return memberTID(active)
}

// nextSorted is nodeSetOp.c's sorted mode for INTERSECT / EXCEPT: both inputs
// are sorted on plan.MergeKeys (every column), so each distinct left row is a
// run of equal left rows; the matching right run is found by advancing the
// right side past smaller keys. The group then emits, per SetOpCmd:
//
//	INTERSECT      1 if both runs are non-empty
//	INTERSECT ALL  min(nLeft, nRight)
//	EXCEPT         1 if the right run is empty
//	EXCEPT ALL     max(nLeft - nRight, 0)
//
// Right-only groups never emit. NULLs compare equal, as set operations
// require, because mergeKeysLess orders two NULLs as equal.
func (o *setOp) nextSorted() (TupleSlot, error) {
	if !o.mergeInit {
		o.mergeInit = true
		o.mergeLive = [2]bool{}
		if err := o.mergeAdvance(0); err != nil {
			return nil, err
		}
		if o.mergeLive[0] {
			if err := o.right.Open(o.ctx); err != nil {
				return nil, err
			}
			if err := o.mergeAdvance(1); err != nil {
				return nil, err
			}
		}
	}
	keys := o.plan.MergeKeys
	keyText := o.mergeTextFlags()
	less := func(a, b []Datum) bool {
		return mergeRecordKeysLess(o.ctx, &o.mergeRecords, keys, keyText, a, b, &o.mergeErr)
	}
	for {
		if o.pendingN > 0 {
			o.pendingN--
			return SlotFromRow(o.plan.Output(), o.pendingRow), nil
		}
		if !o.mergeLive[0] {
			return nil, EOF
		}
		row, gkeys := o.mergeCur[0], o.mergeKeys[0]
		nLeft := 0
		for o.mergeLive[0] && !less(gkeys, o.mergeKeys[0]) && !less(o.mergeKeys[0], gkeys) {
			nLeft++
			if err := o.mergeAdvance(0); err != nil {
				return nil, err
			}
		}
		for o.mergeLive[1] && less(o.mergeKeys[1], gkeys) {
			if err := o.mergeAdvance(1); err != nil {
				return nil, err
			}
		}
		nRight := 0
		for o.mergeLive[1] && !less(gkeys, o.mergeKeys[1]) && !less(o.mergeKeys[1], gkeys) {
			nRight++
			if err := o.mergeAdvance(1); err != nil {
				return nil, err
			}
		}
		if o.mergeErr != nil {
			return nil, o.mergeErr
		}
		o.pendingRow, o.pendingN = row, o.outputs(setOpGroup{left: nLeft, right: nRight})
	}
}

// mergeTextFlags returns sortKeyTextFlags(plan.MergeKeys), computed once.
func (o *setOp) mergeTextFlags() []bool {
	if o.mergeKeyText == nil {
		o.mergeKeyText = sortKeyTextFlags(o.plan.MergeKeys)
	}
	return o.mergeKeyText
}
