package optimizer

import (
	"context"
	"errors"
)

// interrupted is what checkInterrupts panics with. planPanicAsError makes it the
// error of the statement: many callers take an error of a step for "no plan of
// this kind" and go on, and would plan to the end.
type interrupted struct{ err error }

// WithContext returns the settings for planning a statement that ends with ctx.
func (ps PlannerSettings) WithContext(ctx context.Context) PlannerSettings {
	ps.ctx = ctx
	return ps
}

// checkInterrupts is CHECK_FOR_INTERRUPTS. The planner calls it for each
// subquery and each join that it considers.
func checkInterrupts(ctx context.Context) {
	if ctx == nil {
		return
	}
	if err := ctx.Err(); err != nil {
		panic(interrupted{err})
	}
}

func (i interrupted) planError() *PlanError {
	msg := "canceling statement due to user request"
	if errors.Is(i.err, context.DeadlineExceeded) { // only statement_timeout sets one
		msg = "canceling statement due to statement timeout"
	}
	return &PlanError{Code: "57014", Message: msg}
}
