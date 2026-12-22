package executor

import "context"

// XactEvent is xact.h's XactEvent, without the parallel-worker variants.
type XactEvent int

const (
	XactPreCommit XactEvent = iota
	XactCommit
	XactAbort
	XactPrePrepare
	XactPrepare
)

func (e XactEvent) String() string {
	return [...]string{"PRE_COMMIT", "COMMIT", "ABORT", "PRE_PREPARE", "PREPARE"}[e]
}

// SubXactEvent is xact.h's SubXactEvent. START_SUB and COMMIT_SUB are not
// raised: no user of the callbacks here acts on them.
type SubXactEvent int

const (
	SubXactPreCommit SubXactEvent = iota
	SubXactAbort
)

func (e SubXactEvent) String() string {
	return [...]string{"PRE_COMMIT_SUB", "ABORT_SUB"}[e]
}

// NestLevel is GetCurrentTransactionNestLevel within a transaction: 1 plus the
// number of open subtransactions.
func (s *BasicSession) NestLevel() int { return 1 + s.SavepointDepth() }

// XactCallbacks is a session's RegisterXactCallback / RegisterSubXactCallback
// lists plus what is needed to raise each event once. An error aborts only the
// innermost level (AbortCurrentTransaction); the outer ones end when the client
// says so. Levels are nest levels: 1 is the top transaction, N the (N-1)th open
// subtransaction. A nil *XactCallbacks has no callbacks. Not safe for
// concurrent use: a session is one goroutine at a time, and parallel workers
// have none.
type XactCallbacks struct {
	xact []func(context.Context, XactEvent) error
	sub  []func(context.Context, SubXactEvent, int) error

	// ended: the transaction has raised COMMIT, ABORT or PREPARE, and raises
	// nothing more. A failed block stays in this state until the client ends it.
	ended bool
	// failedLevel is the level above 1 that an error aborted and that is still
	// on the stack; 0 when there is none.
	failedLevel int

	// Warning sends the client a WARNING right away. The end of a transaction
	// has no statement context to queue one on.
	Warning func(code, msg, detail, hint, context string)
}

// Register adds a pair of callbacks for the rest of the session. Only the
// errors of PRE_COMMIT, PRE_PREPARE and PRE_COMMIT_SUB are looked at; they turn
// the commit into an abort. sub's level is GetCurrentTransactionNestLevel().
// The context is the one of the statement that commits, which a cancel request
// ends; an abort cannot be interrupted and gets one that never ends.
// As upstream the latest pair runs first.
func (x *XactCallbacks) Register(xact func(context.Context, XactEvent) error, sub func(context.Context, SubXactEvent, int) error) {
	if xact != nil {
		x.xact = append([]func(context.Context, XactEvent) error{xact}, x.xact...)
	}
	if sub != nil {
		x.sub = append([]func(context.Context, SubXactEvent, int) error{sub}, x.sub...)
	}
}

func (x *XactCallbacks) fire(ctx context.Context, e XactEvent) error {
	for _, fn := range x.xact {
		if err := fn(ctx, e); err != nil && (e == XactPreCommit || e == XactPrePrepare) {
			return err
		}
	}
	return nil
}

func (x *XactCallbacks) fireSub(ctx context.Context, e SubXactEvent, level int) error {
	for _, fn := range x.sub {
		if err := fn(ctx, e, level); err != nil && e == SubXactPreCommit {
			return err
		}
	}
	return nil
}

// Begin starts a transaction.
func (x *XactCallbacks) Begin() {
	if x != nil {
		x.ended, x.failedLevel = false, 0
	}
}

// InTransaction reports whether the transaction will still raise its end.
func (x *XactCallbacks) InTransaction() bool { return x != nil && !x.ended }

// PreCommit runs after the deferred triggers and before the ON COMMIT actions
// and the commit record.
func (x *XactCallbacks) PreCommit(ctx *Context) error {
	if x == nil || x.ended {
		return nil
	}
	return x.fire(ctx.interruptContext(), XactPreCommit)
}

// PrePrepare is PreCommit for PREPARE TRANSACTION.
func (x *XactCallbacks) PrePrepare(ctx *Context) error {
	if x == nil || x.ended {
		return nil
	}
	return x.fire(ctx.interruptContext(), XactPrePrepare)
}

func (x *XactCallbacks) end(e XactEvent) {
	if x != nil && !x.ended {
		x.ended = true
		_ = x.fire(context.Background(), e)
	}
}

// Commit, Prepare and Abort end the transaction: whichever comes first counts.
func (x *XactCallbacks) Commit()  { x.end(XactCommit) }
func (x *XactCallbacks) Prepare() { x.end(XactPrepare) }
func (x *XactCallbacks) Abort()   { x.end(XactAbort) }

// PreCommitSub announces the commit of the subtransaction at level.
func (x *XactCallbacks) PreCommitSub(ctx *Context, level int) error {
	if x == nil || x.ended {
		return nil
	}
	return x.fireSub(ctx.interruptContext(), SubXactPreCommit, level)
}

// AbortCurrent is AbortCurrentTransaction after an error at level: it aborts
// that level and no other, which stays on the stack until the client sends
// ROLLBACK or ROLLBACK TO.
func (x *XactCallbacks) AbortCurrent(level int) {
	switch {
	case x == nil || x.ended:
	case level <= 1:
		x.Abort()
	case x.failedLevel != level:
		x.failedLevel = level
		_ = x.fireSub(context.Background(), SubXactAbort, level)
	}
}

// AbortSubs aborts the subtransactions from level from out to level to, which
// are being taken off the stack. One that an error has aborted already is not
// aborted again.
func (x *XactCallbacks) AbortSubs(from, to int) {
	if x == nil || x.ended {
		return
	}
	for level := from; level >= to; level-- {
		if level == x.failedLevel {
			x.failedLevel = 0
			continue
		}
		_ = x.fireSub(context.Background(), SubXactAbort, level)
	}
}

// interruptContext is Ctx, which may be unset.
func (c *Context) interruptContext() context.Context {
	if c == nil || c.Ctx == nil {
		return context.Background()
	}
	return c.Ctx
}
