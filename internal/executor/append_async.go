package executor

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity"
)

// Port of execAsync.c and of the asynchronous part of nodeAppend.c. Everything
// here runs in the session's goroutine: the asynchronous part is the remote
// server's.

// ErrNoAsyncRow is what ForeignScanState.Next returns in an asynchronous scan
// when it has given all rows it has at hand, where postgres_fdw returns an empty
// slot. It is not the end of the scan.
var ErrNoAsyncRow = errors.New("the rows of an asynchronous scan have not arrived")

// ForeignAsyncScanState is the state of a scan whose plan has AsyncCapable set.
// The callbacks do what those of fdwapi.h do. They are called only after
// SetAsync, which follows BeginForeignScan, and only by one Append.
type ForeignAsyncScanState interface {
	ForeignScanState
	SetAsync()
	// Begun is called when all scans that are begun together are, before anything
	// else. BeginForeignScan can leave to it to wait for the remote server.
	Begun() error
	// Ended is called when all scans of the Append are closed without an error.
	// EndForeignScan can leave to it to wait for the remote server.
	Ended() error
	// ForeignAsyncRequest produces a row, or starts to and leaves the request
	// pending.
	ForeignAsyncRequest(areq *AsyncRequest) error
	// ForeignAsyncConfigureWait adds what a pending request waits for to set.
	ForeignAsyncConfigureWait(areq *AsyncRequest, set *AsyncWaitSet) error
	// ForeignAsyncNotify is called when that has happened. The request is no
	// longer pending then.
	ForeignAsyncNotify(areq *AsyncRequest) error
}

// AsyncRequest is the request of an Append to one of its members for a row.
type AsyncRequest struct {
	requestor *asyncAppendOp
	index     int
	op        Operator              // the requestee: the scan, its conditions and its projection
	stats     []*nodeStats          // of the nodes of op, under EXPLAIN ANALYZE
	state     ForeignAsyncScanState // nil if the table is gone

	callbackPending bool
	requestComplete bool
	result          TupleSlot
}

func (r *AsyncRequest) setState(state ForeignScanState) error {
	as, ok := state.(ForeignAsyncScanState)
	if !ok {
		return &ExecError{Code: "XX000", Message: "foreign-data wrapper cannot scan asynchronously"}
	}
	as.SetAsync()
	r.state = as
	return nil
}

// Pending reports callback_pending, and SetPending is ExecAsyncRequestPending.
func (r *AsyncRequest) Pending() bool { return r.callbackPending }

func (r *AsyncRequest) SetPending() {
	r.callbackPending, r.requestComplete, r.result = true, false, nil
}

// ClearPending is for a request that is completed without a notification.
func (r *AsyncRequest) ClearPending() { r.callbackPending = false }

// Complete reports request_complete.
func (r *AsyncRequest) Complete() bool { return r.requestComplete }

// Done is ExecAsyncRequestDone without a row: the scan has ended.
func (r *AsyncRequest) Done() { r.requestComplete, r.result = true, nil }

// Produce runs the requestee on the rows the scan has at hand. It reports
// whether that completed the request.
func (r *AsyncRequest) Produce() (bool, error) {
	slot, err := r.op.Next()
	switch err {
	case nil:
		r.requestComplete, r.result = true, slot
	case ErrNoAsyncRow:
		return false, nil
	case EOF:
		r.Done()
	default:
		return false, err
	}
	return true, nil
}

// Respond is ExecAsyncResponse. Only a wrapper that completes a request outside
// of ForeignAsyncRequest and ForeignAsyncNotify calls it.
func (r *AsyncRequest) Respond() {
	a := r.requestor
	switch {
	case !r.requestComplete: // pending
	case r.result == nil:
		a.remain--
	default:
		a.results = append(a.results, asyncResult{r.op, r.result})
		a.needRequest[r.index] = true
	}
}

// SameRequestor reports whether both requests are of one Append.
func (r *AsyncRequest) SameRequestor(o *AsyncRequest) bool { return r.requestor == o.requestor }

// RequestorBusy reports whether the Append has something else to do than to wait
// for this request: a member that can be asked for its next row.
func (r *AsyncRequest) RequestorBusy() bool { return slices.Contains(r.requestor.needRequest, true) }

// AsyncWaitSet is the WaitEventSet of an Append.
type AsyncWaitSet struct {
	ready []<-chan struct{}
	reqs  []*AsyncRequest
}

// Add waits for ready to be closed on behalf of areq.
func (s *AsyncWaitSet) Add(ready <-chan struct{}, areq *AsyncRequest) {
	s.ready, s.reqs = append(s.ready, ready), append(s.reqs, areq)
}

// Empty reports that nobody has added anything yet.
func (s *AsyncWaitSet) Empty() bool { return len(s.reqs) == 0 }

// wait returns the requests whose event has occurred. If block is set it waits
// until there is one, or until the context ends.
func (s *AsyncWaitSet) wait(ctx context.Context, block bool) []*AsyncRequest {
	occurred := func() (out []*AsyncRequest) {
		for i, ch := range s.ready {
			select {
			case <-ch:
				out = append(out, s.reqs[i])
			default:
			}
		}
		return out
	}
	out := occurred()
	if len(out) > 0 || !block {
		return out
	}
	cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}}
	for _, ch := range s.ready {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
	}
	reflect.Select(cases)
	return occurred()
}

type asyncResult struct {
	from Operator
	slot TupleSlot
}

// asyncAppendMember is a subplan; areq is nil for a synchronous one.
type asyncAppendMember struct {
	op      Operator
	areq    *AsyncRequest
	table   uint32         // the partition it scans
	pruning *appendPruning // nil: none at run time
	pruned  bool
}

// asyncAppendOp is an Append with asynchronous members. All others are setOps.
type asyncAppendOp struct {
	plan    *optimizer.SetOp
	members []asyncAppendMember
	starts  []*appendPruning // the pruning at run time
	ctx     *Context

	begun       bool
	which       int // the synchronous member being read
	syncOpen    bool
	syncDone    bool
	remain      int // asynchronous members that have not ended
	results     []asyncResult
	needRequest []bool // by member
	emitted     Operator
	wait        AsyncWaitSet
}

func buildAsyncAppend(p *optimizer.SetOp, scope *instrumenter) (Operator, error) {
	a := &asyncAppendOp{plan: p}
	for i, n := range optimizer.AppendMembers(p) {
		op, err := buildNode(n, deformBoundFull, scope)
		if err != nil {
			_ = a.Close()
			return nil, err
		}
		m := asyncAppendMember{op: op, table: optimizer.MemberTable(n)}
		areq := &AsyncRequest{requestor: a, index: i, op: op}
		if scan := areq.findScan(); scan != nil {
			m.areq, scan.areq = areq, areq
		}
		a.members = append(a.members, m)
	}
	a.needRequest = make([]bool, len(a.members))
	if p.Prune != nil {
		whole, byMember, starts := newAppendPruning(p)
		a.starts = starts
		for i, n := range optimizer.AppendMembers(p) {
			if a.members[i].pruning = whole; whole == nil {
				a.members[i].pruning = byMember[n]
			}
		}
	}
	return maybeInstrument(p, a, scope), nil
}

// findScan finds the scan of an asynchronous member.
func (r *AsyncRequest) findScan() *foreignScanOp {
	op := r.op
	for {
		switch o := op.(type) {
		case *instrumentedOp:
			r.stats = append(r.stats, o.stats)
			op = o.inner
		case *projectOp:
			op = o.child
		case *filterOp:
			op = o.child
		case *foreignScanOp:
			if o.plan.Async {
				return o
			}
			return nil
		default:
			return nil
		}
	}
}

func (a *asyncAppendOp) Schema() optimizer.Schema { return a.plan.Output() }

// Open is ExecInitAppend or ExecReScanAppend. The synchronous members are opened
// by the first Next, once the requests are on their way, as Open can do a good
// part of a member's work here.
func (a *asyncAppendOp) Open(ctx *Context) error {
	a.ctx = ctx
	if a.syncOpen {
		for _, m := range a.members {
			if m.areq == nil && !rescansItself(m.op) {
				if err := m.op.Close(); err != nil {
					return err
				}
			}
		}
	}
	for _, p := range a.starts {
		p.start(ctx)
	}
	for i := range a.members {
		m := &a.members[i]
		m.pruned = m.pruning.excludes(m.table)
		if m.areq != nil && !m.pruned {
			if err := m.op.Open(ctx); err != nil {
				return cmp.Or(a.membersBegun(i), err)
			}
		}
	}
	if err := a.membersBegun(len(a.members)); err != nil {
		return err
	}
	for _, m := range a.members {
		if m.areq != nil {
			m.areq.callbackPending, m.areq.requestComplete, m.areq.result = false, false, nil
		}
	}
	a.begun, a.syncDone, a.which, a.remain, a.emitted = false, false, -1, 0, nil
	clear(a.results)
	a.results = a.results[:0]
	clear(a.needRequest)
	return nil
}

// membersBegun waits for what the scans of the first n members have begun. Their errors
// come before one of a later member.
func (a *asyncAppendOp) membersBegun(n int) error {
	for _, m := range a.members[:n] {
		if m.areq != nil && !m.pruned && m.areq.state != nil {
			if err := m.areq.state.Begun(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *asyncAppendOp) Close() error {
	var first error
	var ended []ForeignAsyncScanState
	for _, m := range a.members {
		if m.areq == nil && !a.syncOpen {
			continue
		}
		if m.areq != nil && m.areq.state != nil {
			ended = append(ended, m.areq.state) // Close forgets it
		}
		if err := m.op.Close(); err != nil && first == nil {
			first = err
		}
	}
	a.syncOpen = false
	if first != nil || len(ended) == 0 || a.ctx.StatementFailed() {
		return first
	}
	for _, state := range ended {
		if err := state.Ended(); err != nil {
			a.ctx.noteEndError(err)
			return err
		}
	}
	return nil
}

// Next is ExecAppend.
func (a *asyncAppendOp) Next() (TupleSlot, error) {
	if !a.begun {
		if err := a.begin(); err != nil {
			return nil, err
		}
		a.begun = true
	}
	for {
		if err := a.checkInterrupts(); err != nil {
			return nil, err
		}
		if a.syncDone || slices.Contains(a.needRequest, true) {
			slot, err := a.asyncGetNext()
			if slot != nil || err != nil {
				return slot, err
			}
			if a.syncDone {
				return nil, EOF
			}
		}
		op := a.members[a.which].op
		slot, err := op.Next()
		if err == nil {
			a.emitted = op
			return slot, nil
		}
		if err != EOF {
			return nil, err
		}
		if err := op.Close(); err != nil {
			return nil, err
		}
		// Before looking for the end, as this might be it for the asynchronous
		// members.
		if a.remain > 0 {
			if err := a.eventWait(); err != nil {
				return nil, err
			}
		}
		a.chooseNext()
		if a.syncDone && a.remain == 0 && len(a.results) == 0 {
			return nil, EOF
		}
	}
}

// chooseNext is choose_next_subplan_locally.
func (a *asyncAppendOp) chooseNext() {
	for a.which++; a.which < len(a.members); a.which++ {
		if a.members[a.which].areq == nil && !a.members[a.which].pruned {
			return
		}
	}
	a.syncDone = true
}

// begin is ExecAppendAsyncBegin.
func (a *asyncAppendOp) begin() error {
	for _, m := range a.members {
		if m.areq != nil && !m.pruned {
			a.remain++
		}
	}
	for _, m := range a.members {
		if m.areq != nil && !m.pruned {
			if err := m.areq.request(); err != nil {
				return err
			}
		}
	}
	a.syncOpen = true
	for _, m := range a.members {
		if m.areq == nil && !m.pruned {
			if err := m.op.Open(a.ctx); err != nil {
				return err
			}
		}
	}
	a.chooseNext()
	return nil
}

// asyncGetNext is ExecAppendAsyncGetNext. Without a row, the synchronous members
// go on, or all is done if there are none left.
func (a *asyncAppendOp) asyncGetNext() (TupleSlot, error) {
	slot, err := a.asyncRequest()
	if slot != nil || err != nil {
		return slot, err
	}
	for a.remain > 0 {
		if err := a.checkInterrupts(); err != nil {
			return nil, err
		}
		if err := a.eventWait(); err != nil {
			return nil, err
		}
		if slot, err = a.asyncRequest(); slot != nil || err != nil {
			return slot, err
		}
		if !a.syncDone {
			break
		}
	}
	return nil, nil
}

// asyncRequest is ExecAppendAsyncRequest: it returns a result, after asking the
// members that have none for one if necessary.
func (a *asyncAppendOp) asyncRequest() (TupleSlot, error) {
	if len(a.results) == 0 {
		// A request can set these again.
		var need []int
		for i, n := range a.needRequest {
			if n {
				need = append(need, i)
			}
		}
		clear(a.needRequest)
		for _, i := range need {
			if err := a.members[i].areq.request(); err != nil {
				return nil, err
			}
		}
	}
	n := len(a.results)
	if n == 0 {
		return nil, nil
	}
	r := a.results[n-1]
	a.results[n-1] = asyncResult{}
	a.results = a.results[:n-1]
	a.emitted = r.from
	return r.slot, nil
}

// eventWait is ExecAppendAsyncEventWait. It waits only if there is no
// synchronous member to read meanwhile.
func (a *asyncAppendOp) eventWait() error {
	a.wait.ready, a.wait.reqs = a.wait.ready[:0], a.wait.reqs[:0]
	for _, m := range a.members {
		if m.areq != nil && m.areq.callbackPending {
			done := m.areq.timed()
			err := m.areq.state.ForeignAsyncConfigureWait(m.areq, &a.wait)
			done()
			if err != nil {
				return err
			}
		}
	}
	if a.wait.Empty() {
		return nil
	}
	ctx := a.ctx.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if a.ctx.Activity != nil {
		a.ctx.Activity.WaitEventStart(a.ctx.ProcNum, activity.WaitTypeIPC, activity.WaitAppendReady)
	}
	occurred := a.wait.wait(ctx, a.syncDone)
	if a.ctx.Activity != nil {
		a.ctx.Activity.WaitEventEnd(a.ctx.ProcNum)
	}
	for _, r := range occurred {
		// Another callback can have completed it.
		if r.callbackPending {
			r.callbackPending = false
			done := r.timed()
			err := r.state.ForeignAsyncNotify(r)
			done()
			if err != nil {
				return err
			}
			r.Respond()
		}
	}
	return nil
}

func (a *asyncAppendOp) checkInterrupts() error {
	if a.ctx.Ctx != nil {
		if err := a.ctx.Ctx.Err(); err != nil {
			return statementCanceled(err)
		}
	}
	return nil
}

// currentTID is that of the member the last row came from.
func (a *asyncAppendOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	if a.emitted != nil {
		return memberTID(a.emitted)
	}
	return storage.RelFileNode{}, storage.ItemPointer{}, false
}

// request is ExecAsyncRequest.
func (r *AsyncRequest) request() error {
	if r.state == nil {
		r.Done()
		r.Respond()
		return nil
	}
	done := r.timed()
	err := r.state.ForeignAsyncRequest(r)
	done()
	if err != nil {
		return err
	}
	r.Respond()
	return nil
}

// timed starts to count the time of a callback for the nodes of the requestee,
// and the function it returns ends that. The nodes count the time in which the
// callback runs them on their own.
func (r *AsyncRequest) timed() func() {
	if len(r.stats) == 0 || !r.stats[0].timing {
		return func() {}
	}
	start, counted := time.Now(), r.stats[0].totalNs
	return func() {
		d := time.Since(start).Nanoseconds() - (r.stats[0].totalNs - counted)
		for _, s := range r.stats {
			s.loopNs += d
			s.totalNs += d
		}
	}
}
