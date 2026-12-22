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
	if ctx.InTransactionBlock != nil && ctx.InTransactionBlock() {
		return &ExecError{Code: "25001", Message: fmt.Sprintf("%s cannot run inside a transaction block", stmtType)}
	}
	if ctx.RoutineDepth > 0 {
		return &ExecError{Code: "25001", Message: fmt.Sprintf("%s cannot be executed from a function", stmtType)}
	}
	return nil
}
