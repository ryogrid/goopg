package postmaster

import (
	"context"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Outside of a transaction block the Execute messages up to the next Sync are one
// transaction, from the second one on an implicit transaction block
// (start_xact_command, XACT_FLAGS_PIPELINING). connTxState.pipeline holds it between
// two messages.

// takePipeline returns the open transaction of a pipeline and the context of its last
// statement, or nil. If the statement does not put it back with endExecute, it has to
// end it.
func (c *connTxState) takePipeline() (*ownXact, *executor.Context) {
	if c == nil || c.pipeline == nil {
		return nil, nil
	}
	x := c.pipeline
	c.pipeline = nil
	return x, x.ectx
}

// join lets ectx, the context of the next statement of x, go on where prior stopped.
func (x *ownXact) join(ectx, prior *executor.Context) {
	ectx.Tx, ectx.Now = prior.Tx, prior.Now
	ectx.Session, ectx.UncommittedEnums = prior.Session, prior.UncommittedEnums
	if sess, ok := prior.Session.(*executor.BasicSession); ok {
		sess.SetCommandIDs(prior.CommandIDs())
		ectx.UseCommandIDs(sess)
	}
}

// endExecute is the end of an Execute. The transaction goes on until Sync, unless the
// statement needs an immediate commit; the result tells whether it has ended.
func (x *ownXact) endExecute() (ended bool, err error) {
	if !x.open {
		return false, nil
	}
	if x.connTx == nil || x.ectx.NeedImmediateCommit {
		return !x.ectx.CommittedItself, x.commit()
	}
	x.connTx.pipeline = x
	return false, nil
}

// endCopy is the end of a COPY of either protocol.
func (x *ownXact) endCopy(extended bool) error {
	if !extended {
		return x.commit()
	}
	_, err := x.endExecute()
	return err
}

// endOutsideBlock is a COMMIT or ROLLBACK that finds no transaction block, or an
// implicit one: it ends the transaction of the statements before it
// (EndTransactionBlock, UserAbortTransactionBlock).
func (x *ownXact) endOutsideBlock(verb optimizer.TransactionVerb) error {
	switch verb {
	case optimizer.TxRollback:
		x.abort()
	case optimizer.TxCommit:
		return x.commit()
	}
	return nil
}

// queryEndsPipeline commits an open pipeline before a Query message, which
// PostgreSQL makes a part of it. If that fails the message is not run.
func (s *Server) queryEndsPipeline(ctx context.Context, w *libpq.FrameWriter, sess *misc.SessionRegistry, connTx *connTxState) (failed bool) {
	em := s.endPipeline(ctx, w, sess, connTx)
	sess.SetPipelining(false)
	if em == nil {
		return false
	}
	_ = s.writeExtendedMessageError(w, em)
	_ = w.ReadyForQuery()
	return true
}

// endPipeline commits what the Execute messages since the last Sync have done
// (finish_xact_command).
func (s *Server) endPipeline(ctx context.Context, w *libpq.FrameWriter, sess *misc.SessionRegistry, connTx *connTxState) *extendedMessageError {
	x, ectx := connTx.takePipeline()
	if x == nil {
		if !connTx.InExplicit() {
			s.publishPendingNotify(connTx)
			sess.EndImplicitTransaction(true)
		}
		return nil
	}
	_, commitCtx, cancel := statementContext(ctx, sess)
	defer cancel()
	ectx.Ctx = commitCtx
	defer ectx.ReleaseSpillFiles()
	defer ectx.EndJit()
	defer ectx.CloseSubPlans()
	defer wireSequences(ectx, connTx)()
	err := x.commit()
	for _, fields := range executorNoticeFrames(ectx) {
		_ = w.WriteNoticeResponse(fields)
	}
	if err != nil {
		x.abortUnlessReported()
		qerr := newExtendedQueryError(err)
		return &extendedMessageError{Code: qerr.Code, Message: qerr.Message, Detail: qerr.Detail, Hint: qerr.Hint, Context: qerr.Context, Object: qerr.Object, Routine: "postmaster.endPipeline"}
	}
	return nil
}
