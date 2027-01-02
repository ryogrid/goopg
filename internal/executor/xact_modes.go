package executor

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// XactModes are the characteristics of a transaction that AND CHAIN hands on
// (SavedTransactionCharacteristics).
type XactModes struct {
	Isolation            transam.IsolationLevel
	ReadOnly, Deferrable bool
}

// xactModes is what a session keeps about its transaction besides the level.
type xactModes struct {
	readOnly      bool
	readOnlySet   bool // outside a block: readOnly counts, not default_transaction_read_only
	deferrable    bool
	deferrableSet bool // deferrable counts, not default_transaction_deferrable
	snapshotSet   bool // FirstSnapshotSet
	// chained are the modes that AND CHAIN gave the transaction. An abort does not
	// undo them, for they were not set as parameters.
	chained *XactModes
}

// XactModes returns the characteristics of ctx's transaction.
func (c *Context) XactModes() XactModes {
	m := XactModes{Isolation: c.Tx.Isolation, ReadOnly: XactReadOnly(c)}
	if s, ok := c.Session.(*BasicSession); ok && s.modes.deferrableSet {
		m.Deferrable = s.modes.deferrable
	} else {
		m.Deferrable = c.DefaultXactModes().Deferrable
	}
	return m
}

// DefaultXactModes returns those of a new transaction.
func (c *Context) DefaultXactModes() XactModes {
	m := XactModes{Isolation: transam.IsolationReadCommitted, ReadOnly: c.IsStandby || DefaultXactReadOnly(c)}
	if c.GetSetting != nil {
		v, _ := c.GetSetting("default_transaction_deferrable")
		m.Deferrable = gucBoolOn(v)
		v, _ = c.GetSetting("default_transaction_isolation")
		if level, err := transam.ParseIsolationLevel(v); err == nil {
			m.Isolation = level
		}
	}
	return m
}

// KeepInitialXactModes makes the present modes those of InitialXactModes.
func (c *Context) KeepInitialXactModes() {
	if s, ok := c.Session.(*BasicSession); ok {
		m := c.XactModes()
		s.modes.chained = &m
	}
}

// InitialXactModes returns the modes that the transaction began with, without those
// of its BEGIN.
func (c *Context) InitialXactModes() XactModes {
	if s, ok := c.Session.(*BasicSession); ok && s.modes.chained != nil {
		return *s.modes.chained
	}
	return c.DefaultXactModes()
}

// SetXactModes gives a transaction that has just begun, at the level of m, the rest of m.
func (c *Context) SetXactModes(m XactModes) {
	if s, ok := c.Session.(*BasicSession); ok {
		s.modes.readOnly, s.modes.readOnlySet = m.ReadOnly, true
		s.modes.deferrable, s.modes.deferrableSet = m.Deferrable, true
	}
	c.markSerializable()
}

func (c *Context) markSerializable() {
	if c.TxnMgr != nil && c.Tx.Isolation == transam.IsolationSerializable {
		m := c.XactModes()
		c.TxnMgr.MarkSerializableModes(c.Tx.Handle, m.ReadOnly, m.Deferrable)
	}
}

// keepXactReadOnly is called before default_transaction_read_only changes, which must
// not reach an implicit transaction that has begun already.
func (c *Context) keepXactReadOnly() {
	if s, ok := c.Session.(*BasicSession); ok && !s.InExplicitTransaction() && !s.modes.readOnlySet {
		s.modes.readOnly, s.modes.readOnlySet = XactReadOnly(c), true
	}
}

// NoteSnapshot says that a statement of the transaction takes a snapshot. After that its
// isolation level is fixed.
func (s *BasicSession) NoteSnapshot() { s.modes.snapshotSet = true }

// takeSnapshot is NoteSnapshot for a statement inside a function. The first one of a
// transaction that a procedure began takes the snapshot of the transaction.
func (c *Context) takeSnapshot() error {
	s, ok := c.Session.(*BasicSession)
	if !ok || s.modes.snapshotSet {
		return nil
	}
	s.modes.snapshotSet = true
	if c.TxnMgr == nil || c.Tx.Isolation == transam.IsolationReadCommitted || c.TxnMgr.HasTransactionSnapshot(c.Tx) {
		return nil
	}
	snap, err := c.TxnMgr.SnapshotFor(c.Tx)
	if err == nil {
		c.Snap = snap
	}
	return err
}

// StmtRequiresSnapshot is PlannedStmtRequiresSnapshot.
func StmtRequiresSnapshot(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.BeginStmt, *parser.CommitStmt, *parser.RollbackStmt,
		*parser.SavepointStmt, *parser.ReleaseSavepointStmt, *parser.RollbackToSavepointStmt,
		*parser.PrepareTransactionStmt, *parser.CommitPreparedStmt, *parser.RollbackPreparedStmt,
		*parser.LockTableStmt,
		*parser.SetStmt, *parser.ResetStmt, *parser.SetTransactionStmt,
		*parser.ShowStmt, *parser.SetConstraintsStmt,
		*parser.FetchStmt, *parser.ListenStmt, *parser.NotifyStmt, *parser.UnlistenStmt,
		*parser.CheckpointStmt:
		return false
	}
	return true
}

// SetIsolation is check_transaction_isolation and what the level is assigned to.
func (c *Context) SetIsolation(level transam.IsolationLevel) error {
	if c.Tx.Handle == 0 || c.TxnMgr == nil || level == c.Tx.Isolation {
		return nil
	}
	s, _ := c.Session.(*BasicSession)
	switch {
	case s == nil:
		return nil
	case s.modes.snapshotSet:
		return &ExecError{Code: "25001", Message: "SET TRANSACTION ISOLATION LEVEL must be called before any query"}
	case s.SavepointDepth() > 0:
		return &ExecError{Code: "25001", Message: "SET TRANSACTION ISOLATION LEVEL must not be called in a subtransaction"}
	case level == transam.IsolationSerializable && c.IsStandby:
		return &ExecError{Code: "0A000", Message: "cannot use serializable mode in a hot standby",
			Hint: "You can use REPEATABLE READ instead."}
	}
	if err := c.TxnMgr.SetIsolation(c.Tx, level); err != nil {
		return err
	}
	c.Tx.Isolation = level
	if s.inTx {
		s.tx.Isolation = level
	}
	if c.IsolationChanged != nil {
		c.IsolationChanged(level)
	}
	c.markSerializable()
	return nil
}

// setDeferrable is check_transaction_deferrable and the assignment.
func (c *Context) setDeferrable(on bool) error {
	s, ok := c.Session.(*BasicSession)
	if !ok {
		return nil
	}
	if s.SavepointDepth() > 0 {
		return &ExecError{Code: "25001", Message: "SET TRANSACTION [NOT] DEFERRABLE cannot be called within a subtransaction"}
	}
	if s.modes.snapshotSet {
		return &ExecError{Code: "25001", Message: "SET TRANSACTION [NOT] DEFERRABLE must be called before any query"}
	}
	s.modes.deferrable, s.modes.deferrableSet = on, true
	c.markSerializable()
	return nil
}

// ChangeXactModes gives the running transaction the modes of a BEGIN.
func (c *Context) ChangeXactModes(n *optimizer.Transaction) error {
	set := func(name, value string, given bool) error {
		if !given {
			return nil
		}
		_, err := setXactSetting(c, name, value)
		return err
	}
	return cmp.Or(set("transaction_isolation", n.IsolationLevel, n.IsolationLevel != ""),
		set("transaction_read_only", onOff(n.ReadOnly), n.ReadOnly || n.ReadWrite),
		set("transaction_deferrable", onOff(n.Deferrable), n.Deferrable || n.NotDeferrable))
}

// setXactSetting sets a parameter that belongs to the running transaction; ok is false for
// any other name.
func setXactSetting(ctx *Context, name, value string) (ok bool, err error) {
	name = strings.ToLower(name)
	switch name {
	case "transaction_isolation":
		level, perr := transam.ParseIsolationLevel(strings.ToLower(value))
		if perr != nil {
			return true, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid value for parameter \"%s\": \"%s\"", name, value),
				Hint: "Available values: serializable, repeatable read, read committed, read uncommitted."}
		}
		return true, ctx.SetIsolation(level)
	case "transaction_read_only", "transaction_deferrable":
		on := gucBoolOn(value)
		if !on && !isGucBoolOff(value) {
			return true, &ExecError{Code: "22023", Message: fmt.Sprintf("parameter \"%s\" requires a Boolean value", name)}
		}
		if name == "transaction_deferrable" {
			return true, ctx.setDeferrable(on)
		}
		return true, setTransactionReadOnly(ctx, on)
	}
	return false, nil
}

// IsXactSetting tells the parameters that RESET refuses (GUC_NO_RESET).
func IsXactSetting(name string) bool {
	switch strings.ToLower(name) {
	case "transaction_isolation", "transaction_read_only", "transaction_deferrable":
		return true
	}
	return false
}

// importSnapshot is SET TRANSACTION SNAPSHOT (ImportSnapshot): the checks of
// the transaction, then the manager's of the snapshot. M0110-0001r.
func (c *Context) importSnapshot(name string) error {
	s, _ := c.Session.(*BasicSession)
	if s == nil || c.TxnMgr == nil || c.Tx.Handle == 0 {
		return nil
	}
	if s.modes.snapshotSet || s.SavepointDepth() > 0 {
		return &ExecError{Code: "25001", Message: "SET TRANSACTION SNAPSHOT must be called before any query"}
	}
	if c.Tx.Isolation == transam.IsolationReadCommitted {
		return &ExecError{Code: "0A000", Message: "a snapshot-importing transaction must have isolation level SERIALIZABLE or REPEATABLE READ"}
	}
	if err := c.TxnMgr.ImportSnapshot(c.Tx, name, c.CurrentDatabaseOid, XactReadOnly(c)); err != nil {
		var ie *transam.SnapshotImportError
		if errors.As(err, &ie) {
			return &ExecError{Code: ie.Code, Message: ie.Message}
		}
		return err
	}
	s.modes.snapshotSet = true
	snap, err := c.TxnMgr.SnapshotFor(c.Tx)
	if err == nil {
		c.Snap = snap
	}
	return err
}

// exportSnapshot is pg_export_snapshot(): ExportSnapshot(GetActiveSnapshot()).
func (c *Context) exportSnapshot() (string, error) {
	if c.TxnMgr == nil || c.Tx.Handle == 0 {
		return "", &ExecError{Code: "0A000", Message: "pg_export_snapshot is not supported here"}
	}
	if s, ok := c.Session.(*BasicSession); ok && s.SavepointDepth() > 0 {
		return "", &ExecError{Code: "25001", Message: "cannot export a snapshot from a subtransaction"}
	}
	snap := c.Snap
	if c.Tx.Isolation != transam.IsolationReadCommitted {
		var err error
		if snap, err = c.TxnMgr.SnapshotFor(c.Tx); err != nil {
			return "", err
		}
	}
	return c.TxnMgr.ExportSnapshot(c.Tx, snap, c.CurrentDatabaseOid, XactReadOnly(c))
}
