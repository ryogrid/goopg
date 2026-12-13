package postmaster

import (
	"context"

	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/injection"
)

// slotAdvanceSegmentHook is INJECTION_POINT("logical-replication-slot-advance-segment")
// (logical.c LogicalConfirmReceivedLocation) for a backend's SQL decoding:
// a "wait" action blocks the backend, which shows the point's name as its
// wait event in pg_stat_activity (Cluster.pm wait_for_event). The wait ends
// early when the statement's context is cancelled (query cancel,
// pg_terminate_backend, shutdown), as PG's condition-variable sleep does at
// CHECK_FOR_INTERRUPTS; the returned error then aborts the decoding call
// before it saves the slot. M0149-0038.
func (s *Server) slotAdvanceSegmentHook(procNum int32, stmtCtx func() context.Context) func() error {
	return func() error {
		var interrupt <-chan struct{}
		if stmtCtx != nil {
			if c := stmtCtx(); c != nil {
				interrupt = c.Done()
			}
		}
		_, err := injection.Run("logical-replication-slot-advance-segment", injection.Reporter{
			WaitStart: func(typ, ev string) {
				activity.RegisterCustomWaitEvent(ev)
				if s.cfg.Activity != nil {
					s.cfg.Activity.WaitEventStart(procNum, typ, ev)
				}
			},
			WaitEnd: func() {
				if s.cfg.Activity != nil {
					s.cfg.Activity.WaitEventEnd(procNum)
				}
			},
			Interrupt: interrupt,
		})
		return err
	}
}
