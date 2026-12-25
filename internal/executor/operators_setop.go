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
// under SELECT … FOR UPDATE (M0100-0005). Every other variant — UNION
// (DISTINCT), INTERSECT [ALL], EXCEPT [ALL] — buffers both inputs at Open and
// applies the appropriate multiset semantics. M0097-0024.
type setOp struct {
	plan  *optimizer.SetOp
	left  Operator
	right Operator

	// pruning is shared by the links of an Append whose members are partitions,
	// and tables has the partition on each side of this one, 0 for a link.
	pruning *appendPruning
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

	// buffered output (non-streaming variants) produced at Open.
	rows []Row
	idx  int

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
	// group. pendingRow / pendingN are the current group's output copies.
	sorted     bool
	pendingRow Row
	pendingN   int

	// lForms / rForms are those of the columns of each input in dedup keys: by
	// the type of the arm, or else of the result. M0146.
	lForms, rForms keyForms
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
	o.rows = nil
	o.idx = 0
	o.mergeInit, o.mergeErr, o.mergeDue = false, nil, -1
	if o.plan.Prune != nil && o.pruning != nil {
		o.pruning.start(ctx)
	}
	o.leftDone = o.pruning.excludes(o.tables[0])
	o.rightDone = o.pruning.excludes(o.tables[1])

	if !o.leftDone {
		if err := o.left.Open(ctx); err != nil {
			return err
		}
	}
	if !o.rightDone {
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
		o.mergeInit = false
		o.pendingN = 0
		return nil
	}
	if err := o.computeBuffered(); err != nil {
		return err
	}
	return nil
}

func (o *setOp) Close() error {
	var lErr, rErr error
	if o.left != nil {
		lErr = o.left.Close()
	}
	if o.right != nil {
		rErr = o.right.Close()
	}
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
	if o.idx >= len(o.rows) {
		return nil, EOF
	}
	row := o.rows[o.idx]
	o.idx++
	if row == nil {
		return SlotFromRow(o.plan.Output(), Row{}), nil
	}
	return SlotFromRow(o.plan.Output(), row), nil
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

// computeBuffered drains both children and materialises the output rows for
// every non-UNION-ALL variant.
func (o *setOp) computeBuffered() error {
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
	o.lForms, o.rForms = forms(o.left.Schema()), forms(o.right.Schema())
	leftRows, _, err := drainSetOpInput(o.ctx, o.left, o.lForms, false)
	if err != nil {
		return err
	}
	rightRows, rightCount, err := drainSetOpInput(o.ctx, o.right, o.rForms, true)
	if err != nil {
		return err
	}

	switch o.plan.Op {
	case parser.SetOpIntersect:
		o.computeIntersect(leftRows, rightCount)
	case parser.SetOpExcept:
		o.computeExcept(leftRows, rightCount)
	default: // UNION (DISTINCT) — UNION ALL never reaches here.
		o.computeUnionDistinct(leftRows, rightRows)
	}
	return nil
}

// computeUnionDistinct emits each distinct row once, preserving first-seen
// order (left rows before right rows).
func (o *setOp) computeUnionDistinct(leftRows, rightRows []Row) {
	seen := make(map[string]struct{})
	for _, r := range leftRows {
		k := rowKeyTrimmed(o.ctx, r, nil, o.lForms)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		o.rows = append(o.rows, r)
	}
	for _, r := range rightRows {
		k := rowKeyTrimmed(o.ctx, r, nil, o.rForms)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		o.rows = append(o.rows, r)
	}
}

// computeIntersect emits rows present in both inputs. INTERSECT keeps each
// distinct row once; INTERSECT ALL keeps min(leftCount, rightCount) copies.
func (o *setOp) computeIntersect(leftRows []Row, rightCount map[string]int) {
	emitted := make(map[string]int)
	for _, r := range leftRows {
		k := rowKeyTrimmed(o.ctx, r, nil, o.lForms)
		rc := rightCount[k]
		if rc == 0 {
			continue
		}
		if o.plan.All {
			if emitted[k] >= rc {
				continue
			}
		} else if emitted[k] >= 1 {
			continue
		}
		emitted[k]++
		o.rows = append(o.rows, r)
	}
}

// computeExcept emits rows of the left input not cancelled by the right.
// EXCEPT keeps each surviving distinct row once; EXCEPT ALL keeps
// max(0, leftCount-rightCount) copies.
func (o *setOp) computeExcept(leftRows []Row, rightCount map[string]int) {
	emitted := make(map[string]int)
	for _, r := range leftRows {
		k := rowKeyTrimmed(o.ctx, r, nil, o.lForms)
		rc := rightCount[k]
		if o.plan.All {
			// Each of the first rc left occurrences is cancelled.
			if emitted[k] < rc {
				emitted[k]++
				continue
			}
			emitted[k]++
			o.rows = append(o.rows, r)
		} else {
			if rc > 0 {
				continue
			}
			if _, done := emitted[k]; done {
				continue
			}
			emitted[k] = 1
			o.rows = append(o.rows, r)
		}
	}
}

// drainSetOpInput fully consumes an operator, returning the cloned rows in
// order plus a multiset count keyed by rowKey.
func drainSetOpInput(ctx *Context, op Operator, forms keyForms, wantCounts bool) ([]Row, map[string]int, error) {
	var rows []Row
	// The duplicate counts are keyed by the row key, formed in one reused
	// buffer and looked up without a conversion (M0122-0012 slice 81): a key
	// string is allocated once per distinct key, not once per row. TPC-DS
	// Q14's INTERSECT of three ~190 k-row inputs has 3.8 k distinct keys.
	// The left input's counts are never read (computeBuffered), so it forms
	// no keys at all.
	var (
		keyBuf []byte
		slots  map[string]int
		counts []int
	)
	if wantCounts {
		slots = make(map[string]int)
	}
	for {
		slot, err := op.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if slot == nil {
			continue
		}
		// The caller closes op, which frees what a hash table holds.
		owned := cloneRowOwned(slot.Row())
		rows = append(rows, owned)
		if !wantCounts {
			continue
		}
		keyBuf = appendRowKeyTrimmed(ctx, keyBuf[:0], owned, nil, forms)
		if i, ok := slots[string(keyBuf)]; ok {
			counts[i]++
			continue
		}
		slots[string(keyBuf)] = len(counts)
		counts = append(counts, 1)
	}
	if !wantCounts {
		return rows, nil, nil
	}
	out := make(map[string]int, len(slots))
	for k, i := range slots {
		out[k] = counts[i]
	}
	return rows, out, nil
}

// currentTID implements currentTIDProvider for partition UNION ALL scans
// (M0100-0005 follow-up). Only meaningful while streaming; buffered variants
// (INTERSECT/EXCEPT/UNION DISTINCT) have already closed their children and do
// not participate in row locking.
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
		for side := 0; side < 2; side++ {
			if err := o.mergeAdvance(side); err != nil {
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
		n := 0
		switch {
		case o.plan.Op == parser.SetOpIntersect && o.plan.All:
			n = min(nLeft, nRight)
		case o.plan.Op == parser.SetOpIntersect:
			if nLeft > 0 && nRight > 0 {
				n = 1
			}
		case o.plan.All:
			n = max(nLeft-nRight, 0)
		default:
			if nRight == 0 {
				n = 1
			}
		}
		o.pendingRow, o.pendingN = row, n
	}
}

// mergeTextFlags returns sortKeyTextFlags(plan.MergeKeys), computed once.
func (o *setOp) mergeTextFlags() []bool {
	if o.mergeKeyText == nil {
		o.mergeKeyText = sortKeyTextFlags(o.plan.MergeKeys)
	}
	return o.mergeKeyText
}
