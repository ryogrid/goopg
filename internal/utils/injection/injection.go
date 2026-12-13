// Package injection is PostgreSQL's injection-point facility
// (src/backend/utils/misc/injection_point.c) together with the actions of the
// injection_points test module (src/test/modules/injection_points/
// injection_points.c) that recovery TAP tests attach: "error", "notice" and
// "wait".
//
// A point is a named place in the server's code (INJECTION_POINT(name) in
// PG). It does nothing until a test attaches an action to it with
// injection_points_attach(name, action). A "wait" action parks the process
// that reaches the point, reporting the custom wait event `name` of type
// InjectionPoint in pg_stat_activity, until injection_points_wakeup(name)
// releases it.
//
// goopg is one process, so the registry PG keeps in shared memory is a
// package-level value here. M0149-0079a.
package injection

import (
	"errors"
	"fmt"
	"sync"
)

// Limits from injection_point.h (INJ_NAME_MAXLEN) and injection_points.c
// (INJ_MAX_WAIT).
const (
	nameMaxLen = 64
	maxWait    = 8
)

// WaitEventType is the pg_stat_activity.wait_event_type a waiting point
// reports (WaitEventInjectionPointNew → PG_WAIT_INJECTIONPOINT).
const WaitEventType = "InjectionPoint"

var (
	mu       sync.Mutex
	cond     = sync.NewCond(&mu)
	attached = map[string]string{} // name → action
	// waitNames / waitCounts are injection_points.c's InjectionPointSharedState
	// name[] and wait_counts[]: a waiting point holds a slot, and wakeup bumps
	// its counter.
	waitNames  [maxWait]string
	waitCounts [maxWait]uint32
)

// Attach is injection_points_attach: attach action ("error", "notice" or
// "wait") to the named point.
func Attach(name, action string) error {
	switch action {
	case "error", "notice", "wait":
	default:
		return fmt.Errorf("incorrect action \"%s\" for injection point creation", action)
	}
	if len(name) >= nameMaxLen {
		return fmt.Errorf("injection point name %s too long (maximum of %d characters)", name, nameMaxLen-1)
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := attached[name]; ok {
		return fmt.Errorf("injection point \"%s\" already defined", name)
	}
	attached[name] = action
	return nil
}

// Detach is injection_points_detach.
func Detach(name string) error {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := attached[name]; !ok {
		return fmt.Errorf("could not detach injection point \"%s\"", name)
	}
	delete(attached, name)
	return nil
}

// Wakeup is injection_points_wakeup: release the process waiting at name.
func Wakeup(name string) error {
	mu.Lock()
	defer mu.Unlock()
	for i := range waitNames {
		if waitNames[i] == name {
			waitCounts[i]++
			cond.Broadcast()
			return nil
		}
	}
	return fmt.Errorf("could not find injection point %s to wake up", name)
}

// Attached reports whether an action is attached to name.
func Attached(name string) bool {
	mu.Lock()
	defer mu.Unlock()
	_, ok := attached[name]
	return ok
}

// Reporter lets the process running a point show its wait in
// pg_stat_activity (pgstat_report_wait_start / pgstat_report_wait_end).
// Either function may be nil.
type Reporter struct {
	WaitStart func(eventType, event string)
	WaitEnd   func()
	// Interrupt, when non-nil, ends a "wait" early once it is closed —
	// the CHECK_FOR_INTERRUPTS inside PG's ConditionVariableSleep, which
	// lets a cancelled or terminated process leave the point. Run then
	// returns ErrInterrupted.
	Interrupt <-chan struct{}
}

// ErrInterrupted is Run's error for a wait ended through
// Reporter.Interrupt rather than Wakeup.
var ErrInterrupted = errors.New("canceling statement due to user request")

// Run is INJECTION_POINT(name): run the action attached to name, if any.
// "error" returns the error the point raises; "notice" returns its message
// as notice with a nil error; "wait" blocks until Wakeup(name).
func Run(name string, rep Reporter) (notice string, err error) {
	mu.Lock()
	action, ok := attached[name]
	if !ok {
		mu.Unlock()
		return "", nil
	}
	switch action {
	case "error":
		mu.Unlock()
		return "", fmt.Errorf("error triggered for injection point %s", name)
	case "notice":
		mu.Unlock()
		return fmt.Sprintf("notice triggered for injection point %s", name), nil
	}
	// "wait" (injection_wait): take a free slot, then sleep until the slot's
	// counter moves.
	index := -1
	for i := range waitNames {
		if waitNames[i] == "" {
			index = i
			waitNames[i] = name
			break
		}
	}
	if index < 0 {
		mu.Unlock()
		return "", fmt.Errorf("could not find free slot for wait of injection point %s ", name)
	}
	old := waitCounts[index]
	if rep.WaitStart != nil {
		rep.WaitStart(WaitEventType, name)
	}
	interrupted := false
	if rep.Interrupt != nil {
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-rep.Interrupt:
				mu.Lock()
				interrupted = true
				cond.Broadcast()
				mu.Unlock()
			case <-stop:
			}
		}()
	}
	for waitCounts[index] == old && !interrupted {
		cond.Wait()
	}
	waitNames[index] = ""
	wasInterrupted := interrupted && waitCounts[index] == old
	mu.Unlock()
	if rep.WaitEnd != nil {
		rep.WaitEnd()
	}
	if wasInterrupted {
		return "", ErrInterrupted
	}
	return "", nil
}

// reset clears every point and waiter; tests only.
func reset() {
	mu.Lock()
	defer mu.Unlock()
	attached = map[string]string{}
	waitNames = [maxWait]string{}
	waitCounts = [maxWait]uint32{}
}
