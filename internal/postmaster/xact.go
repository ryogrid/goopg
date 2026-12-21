package postmaster

import (
	"github.com/goopg/goopg/internal/executor"
)

// preCommit is the part of CommitTransaction (xact.c) that may still fail and
// run user code, ahead of the ON COMMIT actions and the commit record: deferred
// constraint triggers and checks, and the open cursors. Firing triggers can
// open cursors and materialising a cursor can queue triggers, so the two repeat
// until neither has work left. isPrepare is PREPARE TRANSACTION. An error must
// abort the transaction.
func (s *Server) preCommit(ctx *executor.Context, connTx *connTxState, isPrepare bool) error {
	if connTx == nil {
		return nil
	}
	for {
		if sess := connTx.Session(); sess != nil {
			if err := runDeferredConstraints(ctx, sess); err != nil {
				return err
			}
		}
		changed, err := connTx.preCommitPortals(ctx, isPrepare)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
	}
}

// runDeferredConstraints is AfterTriggerFireDeferred for an explicit block:
// deferred constraint triggers first, then the FOREIGN KEY (23503), UNIQUE /
// PRIMARY KEY (23505) and EXCLUDE (23P01) checks queued on the session. The
// simple-query dispatch bypasses transactionOp.execCommit, so they run here,
// under a fresh snapshot (Manager.FreshSnapshot) so that a concurrently
// committed parent row satisfies an FK check even under REPEATABLE READ.
// 0119-0004, P0-E14.
func runDeferredConstraints(ctx *executor.Context, sess *executor.BasicSession) error {
	for _, run := range []func(*executor.Context, *executor.BasicSession) error{
		executor.RunDeferredTriggerEvents,
		executor.RunDeferredFKChecks,
		executor.RunDeferredUniqueChecks,
		executor.RunDeferredExclusionChecks,
	} {
		if err := run(ctx, sess); err != nil {
			return err
		}
	}
	return nil
}
