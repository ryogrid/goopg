package optimizer

import (
	"iter"
	"slices"
)

// FdwWaitRoutine is for wrappers that ask their server while a query is planned.
type FdwWaitRoutine interface {
	// PlanningWaitsFor is a comparable value for what the planning callbacks may
	// wait for when they are called for the table of scan, or for a join or
	// grouping of it; nil if they never wait. The callbacks for relations with different values can be
	// interleaved, where one calls FdwEnv.Wait; those with the same value are not.
	PlanningWaitsFor(scan *ForeignScan) any
}

// Wait is called by a planning callback after it has sent a request to its server
// and before it reads the answer: the planner may go on with relations of other
// servers until it returns. The caller must not hold a lock. If planning
// ends meanwhile, Wait does not return but panics, for deferred calls to run.
func (e *FdwEnv) Wait() {
	if st := planStateOf(e.Cat); st != nil {
		st.overlap.wait(st)
	}
}

// Reached calls f when it is known whether planning one relation after the other had
// come to the one that is being planned: it had not if one before it fails. That is at the
// end of the loop, or now if the relations are not interleaved.
func (e *FdwEnv) Reached(f func(reached bool)) {
	if st := planStateOf(e.Cat); st != nil && st.overlap != nil && st.overlap.asked != nil {
		o := st.overlap
		*o.asked = append(*o.asked, reachedCall{o.at, f})
		return
	}
	f(true)
}

type reachedCall struct {
	relation int
	f        func(reached bool)
}

// overlapping is a loop of planState.overlapped while one of its coroutines runs.
type overlapping struct {
	yield func(struct{}) bool
	// depth and draft are those of planState outside the loop. A callback for
	// another query level that is planned below it must not give up its turn,
	// since planState describes that level then.
	depth int
	draft *bool
	at    int // the relation being planned
	asked *[]reachedCall
}

func (o *overlapping) wait(st *planState) {
	if o == nil || st.depth != o.depth || st.draft != o.draft {
		return
	}
	if !o.yield(struct{}{}) {
		panic(overlapStopped{})
	}
}

// overlapStopped is the panic of a coroutine that is not needed any more.
type overlapStopped struct{}

// waitsFor is FdwWaitRoutine for the relation of c, which can be nil.
func (c *FdwRelContext) waitsFor() any {
	if c == nil || c.Scan == nil {
		return nil
	}
	return waitsFor(c.Scan)
}

func waitsFor(scan *ForeignScan) any {
	for _, base := range scan.BaseRels() {
		if r, ok := base.Routine.(FdwWaitRoutine); ok {
			if key := r.PlanningWaitsFor(base); key != nil {
				return key
			}
		}
	}
	return nil
}

// overlapped calls f for 0 to len(keys)-1, and is false if f was for one of them:
// the relations after that one do not count then. keys[i] is what planning
// relation i may wait for. Those with the same key are planned in their order. While
// one waits (FdwEnv.Wait), those with other keys go on, but never two at a time.
func (st *planState) overlapped(keys []any, f func(i int) bool) bool {
	var lanes [][]int // the relations of each key
	var own []int     // those without
	at := map[any]int{}
	for i, k := range keys {
		if k == nil {
			own = append(own, i)
			continue
		}
		l, ok := at[k]
		if !ok {
			l = len(lanes)
			at[k], lanes = l, append(lanes, nil)
		}
		lanes[l] = append(lanes[l], i)
	}
	if st == nil || st.overlap != nil || len(lanes) < 2 {
		for i := range keys {
			if !f(i) {
				return false
			}
		}
		return true
	}

	// The error that counts is that of the first relation that has one, as in a
	// plain loop; noteFdwError keeps the first in time.
	before := st.fdwErr
	failed, noted, failure := len(keys), len(keys), before
	ended := -1 // the last one that ended planning (noteFdwError)
	run := func(i int) (ok bool) {
		defer func() {
			if !ok {
				failed = min(failed, i)
			}
			if r := recover(); r != nil {
				if _, isError := r.(wrapperFailed); !isError {
					panic(r)
				}
				ended = i
			}
			if st.fdwErr != before && i < noted {
				noted, failure = i, st.fdwErr
			}
			st.fdwErr = before
		}()
		return f(i)
	}
	for _, i := range own {
		if i < failed && !run(i) {
			break
		}
	}

	type lane struct {
		overlapping
		err  error // planState.fdwErr of that one
		next func() (struct{}, bool)
		stop func()
	}
	var waiting []*lane
	var asked []reachedCall
	defer func() { // also if a lane panics
		st.overlap = nil
		for _, a := range asked {
			a.f(a.relation <= failed)
		}
	}()
	for _, rels := range lanes {
		l := &lane{overlapping: overlapping{depth: st.depth, draft: st.draft, at: rels[0], asked: &asked}, err: before}
		l.next, l.stop = iter.Pull(func(yield func(struct{}) bool) {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(overlapStopped); !ok {
						panic(r)
					}
				}
			}()
			l.yield = yield
			for _, i := range rels {
				if l.at = i; i > failed || !run(i) {
					return
				}
			}
		})
		defer l.stop() // no-op for one that has ended
		waiting = append(waiting, l)
	}
	for len(waiting) > 0 {
		for _, l := range slices.Clone(waiting) {
			more := false
			if l.at < failed {
				st.overlap, st.fdwErr = &l.overlapping, l.err
				_, more = l.next()
				l.err = st.fdwErr
				st.overlap, st.fdwErr = nil, before
			} else {
				l.stop()
			}
			if !more {
				waiting = slices.DeleteFunc(waiting, func(o *lane) bool { return o == l })
			}
		}
	}
	if noted <= failed {
		st.fdwErr = failure
	}
	if ended >= 0 && ended == failed {
		panic(wrapperFailed{st.fdwErr})
	}
	return failed == len(keys)
}

// overlappedErr is overlapped for an f that returns an error, and returns the first.
func (st *planState) overlappedErr(keys []any, f func(i int) error) error {
	errs := make([]error, len(keys))
	st.overlapped(keys, func(i int) bool {
		errs[i] = f(i)
		return errs[i] == nil
	})
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
