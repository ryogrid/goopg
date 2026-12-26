package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Read-only transactions, as PG 18.3 enforces them (M0149-0009a).
//
// StartTransaction sets XactReadOnly = DefaultXactReadOnly ||
// RecoveryInProgress() (access/transam/xact.c); BEGIN / SET TRANSACTION
// READ ONLY | READ WRITE and SET transaction_read_only then change it under
// check_transaction_read_only's rules (commands/variable.c). Writes are
// refused by ExecCheckXactReadOnly (executor/execMain.c) for DML and row
// locks, and by standard_ProcessUtility's ClassifyUtilityCommandAsReadOnly
// gate (tcop/utility.c) for utility statements, which during recovery also
// refuses the commands that are allowed in a read-only transaction but not
// on a standby (PreventCommandDuringRecovery). A goopg hot standby used to
// accept CREATE TABLE, INSERT and txid_current() and silently diverge from
// its primary.

// XactReadOnly is PG's XactReadOnly for the statement ctx runs: always on a
// standby, the block's mode inside a transaction block, and
// default_transaction_read_only for an implicit (single-statement)
// transaction.
func XactReadOnly(ctx *Context) bool {
	if ctx == nil {
		return false
	}
	if ctx.IsStandby {
		return true
	}
	if ctx.Session != nil && ctx.Session.InExplicitTransaction() {
		return ctx.Session.IsReadOnlyTxn()
	}
	if s, ok := ctx.Session.(*BasicSession); ok && s.modes.readOnlySet {
		return s.modes.readOnly
	}
	return DefaultXactReadOnly(ctx)
}

// DefaultXactReadOnly reads default_transaction_read_only.
func DefaultXactReadOnly(ctx *Context) bool {
	if ctx == nil || ctx.GetSetting == nil {
		return false
	}
	v, ok := ctx.GetSetting("default_transaction_read_only")
	return ok && gucBoolOn(v)
}

func isGucBoolOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "false", "no", "0", "f", "n":
		return true
	}
	return false
}

func gucBoolOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "yes", "1", "t", "y":
		return true
	}
	return false
}

// preventCommandIfReadOnly is PreventCommandIfReadOnly.
func preventCommandIfReadOnly(ctx *Context, cmd string) error {
	if XactReadOnly(ctx) {
		return &ExecError{Code: "25006", Message: "cannot execute " + cmd + " in a read-only transaction"}
	}
	return nil
}

// preventCommandDuringRecovery is PreventCommandDuringRecovery.
func preventCommandDuringRecovery(ctx *Context, cmd string) error {
	if ctx != nil && ctx.IsStandby {
		return &ExecError{Code: "25006", Message: "cannot execute " + cmd + " during recovery"}
	}
	return nil
}

// checkXactReadOnlyTarget is ExecCheckXactReadOnly for a statement that
// writes (or row-locks) tbl: refused in a read-only transaction unless tbl
// is a temporary relation (isTempNamespace). A standby has no temporary
// relations, so there every write is refused.
func checkXactReadOnlyTarget(ctx *Context, cmd string, tbl *catalog.Table) error {
	if !XactReadOnly(ctx) {
		return nil
	}
	if tbl != nil && tbl.Temp && !ctx.IsStandby {
		return nil
	}
	return preventCommandIfReadOnly(ctx, cmd)
}

// checkCopyFromReadOnly: COPY FROM is allowed in a read-only transaction
// by the utility gate but not during recovery (tag COPY), and DoCopy then
// refuses it into a non-temporary table (PreventCommandIfReadOnly("COPY
// FROM"), commands/copy.c).
func checkCopyFromReadOnly(ctx *Context, tbl *catalog.Table) error {
	if err := preventCommandDuringRecovery(ctx, "COPY"); err != nil {
		return err
	}
	return checkXactReadOnlyTarget(ctx, "COPY FROM", tbl)
}

// lockRowsCommandName is CreateCommandName for a SELECT with row marks: the
// first locking clause's strength names it.
func lockRowsCommandName(locks []optimizer.LockedRel) string {
	if len(locks) == 0 {
		return "SELECT"
	}
	switch locks[0].Strength {
	case optimizer.LockStrengthForShare:
		return "SELECT FOR SHARE"
	case optimizer.LockStrengthForNoKeyUpdate:
		return "SELECT FOR NO KEY UPDATE"
	case optimizer.LockStrengthForKeyShare:
		return "SELECT FOR KEY SHARE"
	}
	return "SELECT FOR UPDATE"
}

// Read-only classification flags (ClassifyUtilityCommandAsReadOnly).
const (
	commandOKInReadOnlyTxn = 1 << iota
	commandOKInParallelMode
	commandOKInRecovery
	commandIsStrictlyReadOnly = commandOKInReadOnlyTxn | commandOKInParallelMode | commandOKInRecovery
	commandIsNotReadOnly      = 0
)

// classifyUtilityReadOnly is ClassifyUtilityCommandAsReadOnly over goopg's
// statement types. Every catalog-changing statement is
// COMMAND_IS_NOT_READ_ONLY; the exceptions are listed explicitly.
func classifyUtilityReadOnly(stmt parser.Stmt) int {
	switch s := stmt.(type) {
	case *parser.DoStmt, *parser.AlterSystemStmt, *parser.ShowStmt,
		*parser.ExplainStmt, *parser.CheckpointStmt, *parser.CallStmt:
		return commandIsStrictlyReadOnly
	case *parser.SetStmt, *parser.ResetStmt, *parser.SetTransactionStmt,
		*parser.SetConstraintsStmt, *parser.DiscardStmt, *parser.PrepareStmt,
		*parser.ExecuteStmt, *parser.DeallocateStmt:
		return commandOKInRecovery | commandOKInReadOnlyTxn
	case *parser.VacuumStmt, *parser.AnalyzeStmt, *parser.ReindexStmt, *parser.ClusterStmt:
		return commandOKInReadOnlyTxn
	case *parser.LockTableStmt:
		// LOCK in a mode stronger than ROW EXCLUSIVE is a "write" lock.
		if lockModeAboveRowExclusive(s.Mode) {
			return commandOKInReadOnlyTxn
		}
		return commandIsStrictlyReadOnly
	}
	return commandIsNotReadOnly
}

// lockModeAboveRowExclusive reports stmt->mode > RowExclusiveLock. The
// parser stores the lock's name (AccessShareLock, …; LockModeName); an
// absent mode is ACCESS EXCLUSIVE.
func lockModeAboveRowExclusive(mode string) bool {
	switch strings.ToUpper(strings.ReplaceAll(mode, " ", "")) {
	case "ACCESSSHARELOCK", "ROWSHARELOCK", "ROWEXCLUSIVELOCK",
		"ACCESSSHARE", "ROWSHARE", "ROWEXCLUSIVE":
		return false
	}
	return true
}

// checkUtilityReadOnly is standard_ProcessUtility's read-only gate: a
// statement that is not strictly read-only, run while XactReadOnly, is
// refused unless it is allowed in a read-only transaction, and during
// recovery unless it is also allowed in recovery. tag is the statement's
// command tag (CreateCommandTag).
func checkUtilityReadOnly(ctx *Context, stmt parser.Stmt, tag string) error {
	flags := classifyUtilityReadOnly(stmt)
	if flags == commandIsStrictlyReadOnly || !XactReadOnly(ctx) {
		return nil
	}
	if flags&commandOKInReadOnlyTxn == 0 {
		if err := preventCommandIfReadOnly(ctx, tag); err != nil {
			return err
		}
	}
	if flags&commandOKInRecovery == 0 {
		return preventCommandDuringRecovery(ctx, tag)
	}
	return nil
}

// setTransactionReadWrite is check_transaction_read_only for a change to
// read-write mode (SET TRANSACTION READ WRITE, SET transaction_read_only =
// off, BEGIN READ WRITE) inside a read-only transaction: refused inside a
// subtransaction (25001) and during recovery (0A000).
func checkSetTransactionReadWrite(ctx *Context) error {
	if !XactReadOnly(ctx) {
		return nil
	}
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.InExplicitTransaction() && sess.SavepointDepth() > 0 {
		return &ExecError{Code: "25001", Message: "cannot set transaction read-write mode inside a read-only transaction"}
	}
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.modes.snapshotSet {
		return &ExecError{Code: "25001", Message: "transaction read-write mode must be set before any query"}
	}
	if ctx.IsStandby {
		return &ExecError{Code: "0A000", Message: "cannot set transaction read-write mode during recovery"}
	}
	return nil
}

// setTransactionReadOnly applies a READ ONLY (ro) or READ WRITE change to
// the current transaction.
func setTransactionReadOnly(ctx *Context, ro bool) error {
	if !ro {
		if err := checkSetTransactionReadWrite(ctx); err != nil {
			return err
		}
	}
	if ctx.Session != nil {
		ctx.Session.SetReadOnlyTxn(ro)
		ctx.markSerializable()
	}
	return nil
}

// beginReadOnlyMode is the mode a new transaction block starts in:
// READ ONLY, else READ WRITE, else default_transaction_read_only; on a
// standby always read-only, and READ WRITE is refused (StartTransaction,
// then check_transaction_read_only on the BEGIN's READ WRITE item).
func beginReadOnlyMode(ctx *Context, readOnly, readWrite bool) (bool, error) {
	if ctx != nil && ctx.IsStandby {
		if readWrite && !readOnly {
			return true, &ExecError{Code: "0A000", Message: "cannot set transaction read-write mode during recovery"}
		}
		return true, nil
	}
	if readOnly {
		return true, nil
	}
	if readWrite {
		return false, nil
	}
	return DefaultXactReadOnly(ctx), nil
}

// BeginReadOnlyMode exports beginReadOnlyMode for the postmaster's BEGIN
// fast path.
func BeginReadOnlyMode(ctx *Context, readOnly, readWrite bool) (bool, error) {
	return beginReadOnlyMode(ctx, readOnly, readWrite)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
