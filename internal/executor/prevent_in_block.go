package executor

import "fmt"

// preventInTransactionBlock is xact.c PreventInTransactionBlock for a
// top-level utility command that must run in its own transaction (VACUUM,
// REINDEX CONCURRENTLY, ...): 25001 "%s cannot run inside a transaction
// block" inside an explicit block or an implicit one (a multi-statement
// simple query, or the second and later statements of an extended-protocol
// pipeline), and "%s cannot be executed from a function" inside a routine.
// M0095-0004i5a.
func preventInTransactionBlock(ctx *Context, stmtType string) error {
	if ctx == nil {
		return nil
	}
	inBlock := ctx.Session != nil && ctx.Session.InExplicitTransaction()
	if inBlock || ctx.InTransactionBlock != nil && ctx.InTransactionBlock() {
		return &ExecError{Code: "25001", Message: fmt.Sprintf("%s cannot run inside a transaction block", stmtType)}
	}
	if ctx.RoutineDepth > 0 {
		return &ExecError{Code: "25001", Message: fmt.Sprintf("%s cannot be executed from a function", stmtType)}
	}
	ctx.NeedImmediateCommit = true
	return nil
}

// runsOwnTransactions is preventInTransactionBlock for a command that commits on
// its way.
func runsOwnTransactions(ctx *Context, stmtType string) error {
	if err := preventInTransactionBlock(ctx, stmtType); err != nil {
		return err
	}
	if ctx != nil {
		ctx.CommittedItself = true
	}
	return nil
}
