package executor

import "github.com/goopg/goopg/internal/parser"

// execRoleStmt hands CREATE / ALTER ROLE to the server, which has the roles'
// credentials.
func (o *ddlOp) execRoleStmt(s *parser.RoleStmt) error {
	if o.ctx.RoleDDL == nil {
		return &ExecError{Code: "0A000", Message: DDLCommandTag(s) + " is not supported here"}
	}
	return o.ctx.RoleDDL(o.ctx, s)
}

// OnRollback runs undo when the statement's changes are rolled back.
func (ctx *Context) OnRollback(undo func()) {
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(undo)
	}
}
