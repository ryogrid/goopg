package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// SQL-callable replication-slot management functions.
//
// goopg reached M0130-S10 with slots creatable only over the replication
// protocol (CREATE_REPLICATION_SLOT / DROP_REPLICATION_SLOT, see
// internal/server/replication.go). Upstream also exposes them as ordinary
// SQL functions in pg_proc — postgres/src/backend/replication/slotfuncs.c
// `pg_create_physical_replication_slot` (OID 3779) and
// `pg_drop_replication_slot` (OID 3780) — and both are already seeded into
// goopg's pg_proc, so `SELECT pg_create_physical_replication_slot('s')`
// resolved in the catalog but fell through the executor's builtin switch
// with 42883. M-NIGHTLY AI-20260810-011258-003.
//
// Both functions delegate to the SAME *wal.Slots registry the walsender
// commands use (Context.ReplSlots), so the SQL and wire entry points cannot
// drift apart.

// replSlotExecError maps a wal slot-registry error onto the SQLSTATE
// upstream raises for it. Mirrors internal/server.replicationSlotErrCode —
// the two must agree, since a client cannot tell which entry point served
// the request.
func replSlotExecError(err error, pos int, prefix string) *ExecError {
	code := "XX000"
	switch {
	case errors.Is(err, xlog.ErrSlotExists):
		code = "42710" // duplicate_object
	case errors.Is(err, xlog.ErrSlotNotFound):
		code = "42704" // undefined_object
	case errors.Is(err, xlog.ErrSlotInUse):
		// object_in_use; PG reports it without a statement position.
		return &ExecError{Code: "55006", Message: prefix + err.Error()}
	case errors.Is(err, xlog.ErrSlotInvalidName):
		code = "22023" // invalid_parameter_value
	}
	return &ExecError{Code: code, Pos: pos, Message: prefix + err.Error()}
}

// replSlotBoolArg evaluates optional boolean argument `idx`, defaulting to
// `def` when the argument is absent or NULL.
func replSlotBoolArg(x *optimizer.FuncCall, idx int, def bool, slot SlotView, ctx *Context) (bool, error) {
	if len(x.Args) <= idx {
		return def, nil
	}
	d, err := evalExprSlot(x.Args[idx], slot, ctx)
	if err != nil {
		return false, err
	}
	if d.IsNull() {
		return def, nil
	}
	return d.BoolValue(), nil
}

// evalPgCreatePhysicalReplicationSlot implements
//
//	pg_create_physical_replication_slot(slot_name name,
//	                                    immediately_reserve boolean DEFAULT false,
//	                                    temporary boolean DEFAULT false)
//	  → record (slot_name name, lsn pg_lsn)
//
// Upstream (slotfuncs.c) returns the slot's name plus the reserved LSN,
// where the LSN column is NULL unless `immediately_reserve` was passed —
// without it, upstream defers WAL reservation until a walsender attaches.
// Such a slot has no restart_lsn and holds back no WAL until then.
// M0149-0078a. A reserving slot starts at the current write position, where
// PG starts at the last checkpoint's redo pointer (ReplicationSlotReserveWal,
// slot.c); deferral ledger.
func evalPgCreatePhysicalReplicationSlot(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) == 0 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(),
			Message: "pg_create_physical_replication_slot requires a slot name"}
	}
	if ctx.ReplSlots == nil {
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(),
			Message: "replication slots are not configured on this server"}
	}
	nameD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if nameD.IsNull() {
		// Upstream is STRICT on slot_name: a NULL argument yields NULL
		// without touching the registry.
		return NullDatum, nil
	}
	name := nameD.StringValue()

	reserve, err := replSlotBoolArg(x, 1, false, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	temporary, err := replSlotBoolArg(x, 2, false, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if temporary {
		// A temporary slot lives only for the creating session and is
		// dropped on disconnect. wal.Slots has no session ownership, so
		// refuse rather than silently persist a slot the caller expects
		// to disappear. Deferral-ledger row: session-scoped slots.
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(),
			Message: "temporary replication slots are not supported"}
	}

	// Reserve at the last checkpoint's redo pointer, as
	// ReplicationSlotReserveWal does for a physical slot (GetRedoRecPtr);
	// replyCreateReplicationSlot's RESERVE_WAL does the same. Without
	// immediately_reserve the slot reserves nothing. M0149-0079b.
	var startLSN uint64
	if reserve && ctx.WAL != nil {
		var redo1 uint64
		if ctx.Checkpointer != nil {
			redo1 = ctx.Checkpointer.CheckpointRedoLSN()
		}
		if redo1 == 0 {
			// Before this run's first checkpoint, GetRedoRecPtr is the
			// redo pointer recovery started from (pg_control).
			redo1 = control.StartupRedoLSN1(ctx.DataDir)
		}
		startLSN = xlog.PhysicalSlotReserveLSN(redo1, ctx.WAL.WrittenLSN())
	}
	repSlot, err := ctx.ReplSlots.Create(name, xlog.SlotPhysical, startLSN)
	if err != nil {
		return Datum{}, replSlotExecError(err, x.Pos(), "")
	}

	// Render the (slot_name, lsn) record in upstream's composite text
	// form. goopg has no composite Datum kind yet, so the value is a
	// text rendering of the row — byte-identical to what psql prints for
	// the record, but typed text rather than record (ledger row).
	lsnCol := ""
	if reserve {
		lsnCol = fmt.Sprintf("%X/%X", uint32(repSlot.RestartLSN>>32), uint32(repSlot.RestartLSN))
	}
	return NewStringDatum(fmt.Sprintf("(%s,%s)", repSlot.Name, lsnCol)), nil
}

// evalPgCreateLogicalReplicationSlot implements
//
//	pg_create_logical_replication_slot(slot_name name, plugin name,
//	    temporary boolean DEFAULT false, twophase boolean DEFAULT false,
//	    failover boolean DEFAULT false) → record (slot_name name, lsn pg_lsn)
//
// (slotfuncs.c). The slot starts where CREATE_REPLICATION_SLOT ... LOGICAL
// starts one: at the end of the last WAL record, PG's 0-based position
// (replyCreateReplicationSlot), so pg_logical_slot_*_changes decode every
// change made after it. pgoutput is the only output plugin goopg has.
// M0149-0060.
func evalPgCreateLogicalReplicationSlot(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) < 2 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(),
			Message: "pg_create_logical_replication_slot requires a slot name and a plugin"}
	}
	if ctx.ReplSlots == nil {
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(),
			Message: "replication slots are not configured on this server"}
	}
	// CheckLogicalDecodingRequirements (logical.c).
	if lvl, ok := ctx.GetSetting("wal_level"); ok && !strings.EqualFold(lvl, "logical") {
		return Datum{}, &ExecError{Code: "55000", Message: `logical decoding requires "wal_level" >= "logical"`}
	}
	nameD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	pluginD, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if nameD.IsNull() || pluginD.IsNull() {
		return NullDatum, nil // STRICT
	}
	temporary, err := replSlotBoolArg(x, 2, false, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if temporary {
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(),
			Message: "temporary replication slots are not supported"}
	}
	// failover (argument 5): the slot is synchronized to standbys by their
	// slot sync workers. ReplicationSlotCreate refuses it on a standby.
	// M0149-0038.
	failover, err := replSlotBoolArg(x, 4, false, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if failover && ctx.IsStandby {
		return Datum{}, &ExecError{Code: "55000", Pos: x.Pos(),
			Message: "cannot enable failover for a replication slot created on the standby"}
	}
	if plugin := pluginD.StringValue(); plugin != "pgoutput" && plugin != "test_decoding" {
		// LoadOutputPluginCallbacks: an output plugin goopg does not have.
		return Datum{}, &ExecError{Code: "58P01", Pos: x.Pos(),
			Message: fmt.Sprintf("could not access file \"%s\": No such file or directory", plugin)}
	}
	var startLSN uint64
	if ctx.WAL != nil {
		startLSN = ctx.WAL.WrittenLSN()
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return Datum{}, &ExecError{Code: "XX000", Message: "pg_create_logical_replication_slot: catalog unavailable"}
	}
	dbOID, ok := im.DatabaseDisplayOIDByName(currentDatabaseName(ctx))
	if !ok {
		return Datum{}, &ExecError{Code: "3D000",
			Message: fmt.Sprintf("database \"%s\" does not exist", currentDatabaseName(ctx))}
	}
	repSlot, err := ctx.ReplSlots.CreateLogical(nameD.StringValue(), pluginD.StringValue(), dbOID, startLSN)
	if err != nil {
		return Datum{}, replSlotExecError(err, x.Pos(), "")
	}
	if failover {
		if err := ctx.ReplSlots.SetFailover(repSlot.Name, true); err != nil {
			return Datum{}, err
		}
	}
	// ReplicationSlotReserveWal: the running-xacts record right after the
	// slot's restart point. M0149-0036 / M0149-0129. Not in recovery: it would
	// stand where the primary's next record belongs.
	if !ctx.IsStandby {
		if err := LogStandbySnapshot(ctx.WAL, ctx.TxnMgr); err != nil {
			return Datum{}, err
		}
	}
	// DecodingContextFindStartpoint has read the WAL up to the slot's start,
	// so it is flushed. M0149-0111.
	if ctx.WAL != nil {
		if err := ctx.WAL.FlushUpTo(ctx.WAL.WrittenLSN()); err != nil {
			return Datum{}, err
		}
	}
	// CreateInitDecodingContext: catalog_xmin =
	// GetOldestSafeDecodingTransactionId. M0149-0036.
	if ctx.TxnMgr != nil {
		_ = ctx.ReplSlots.AdvanceCatalogXmin(repSlot.Name, uint64(ctx.TxnMgr.OldestRunningXid()))
	}
	DropReplSlotStats(repSlot.Name) // pgstat_create_replslot: fresh statistics
	return NewStringDatum(fmt.Sprintf("(%s,%X/%X)", repSlot.Name, uint32(repSlot.RestartLSN>>32), uint32(repSlot.RestartLSN))), nil
}

// evalPgDropReplicationSlot implements
//
//	pg_drop_replication_slot(slot_name name) → void
//
// Upstream (slotfuncs.c) errors if the slot does not exist or is held by
// an active walsender; wal.Slots.Drop enforces the same two conditions.
func evalPgDropReplicationSlot(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) == 0 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(),
			Message: "pg_drop_replication_slot requires a slot name"}
	}
	if ctx.ReplSlots == nil {
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(),
			Message: "replication slots are not configured on this server"}
	}
	nameD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if nameD.IsNull() {
		return NullDatum, nil
	}
	// ReplicationSlotDrop (slot.c): in recovery a slot synced from the
	// primary cannot be dropped by the user. M0149-0072c.
	if ctx.IsStandby {
		if sl, err := ctx.ReplSlots.Get(nameD.StringValue()); err == nil && sl.Synced {
			return Datum{}, &ExecError{Code: "55000",
				Message: fmt.Sprintf("cannot drop replication slot \"%s\"", nameD.StringValue()),
				Detail:  "This replication slot is being synchronized from the primary server."}
		}
	}
	if err := ctx.ReplSlots.Drop(nameD.StringValue()); err != nil {
		return Datum{}, replSlotExecError(err, x.Pos(), "")
	}
	DropReplSlotStats(nameD.StringValue()) // pgstat_drop_replslot
	return NullDatum, nil
}

// evalPgReplicationSlotAdvance implements
//
//	pg_replication_slot_advance(slot_name name, upto_lsn pg_lsn)
//	  → record (slot_name name, end_lsn pg_lsn)
//
// (slotfuncs.c). The target is capped at the WAL flushed so far — on a
// standby, at the WAL replayed (GetXLogReplayRecPtr) — and an invalid
// (0/0) target is an error. Physical slots move restart_lsn
// (pg_physical_replication_slot_advance); advancing a logical slot needs
// a fast-forward decoding pass up to the target
// (pg_logical_replication_slot_advance, ctx.LogicalSlotAdvance; M0149-0035a).
// M0149-0077j.
func evalPgReplicationSlotAdvance(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 {
		return Datum{}, &ExecError{Code: "42883",
			Message: "function pg_replication_slot_advance does not exist"}
	}
	if ctx.ReplSlots == nil {
		return Datum{}, &ExecError{Code: "0A000",
			Message: "replication slots are not configured on this server"}
	}
	nameD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	lsnD, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if nameD.IsNull() || lsnD.IsNull() {
		return NullDatum, nil // STRICT
	}
	target, err := parsePgLSN(lsnD.StringValue())
	if err != nil {
		return Datum{}, &ExecError{Code: "22P02",
			Message: fmt.Sprintf("invalid input syntax for type pg_lsn: \"%s\"", lsnD.StringValue())}
	}
	if target == 0 {
		return Datum{}, &ExecError{Code: "22023", Message: "invalid target WAL LSN"}
	}
	name := nameD.StringValue()
	var limit uint64
	if ctx.IsStandby {
		if ctx.RecoveryLSNs != nil {
			_, limit = ctx.RecoveryLSNs()
		}
	} else if ctx.WAL != nil {
		limit = ctx.WAL.FlushedLSN()
	}
	moveto := min(target, limit)
	if sl, gerr := ctx.ReplSlots.Get(name); gerr == nil && sl.Kind != xlog.SlotPhysical {
		// pg_logical_replication_slot_advance. M0149-0035a.
		if ctx.LogicalSlotAdvance == nil {
			return Datum{}, &ExecError{Code: "0A000",
				Message: "advancing a logical replication slot is not supported"}
		}
		end, aerr := ctx.LogicalSlotAdvance(name, moveto, logicalMessageDBOid(ctx))
		if aerr != nil {
			return Datum{}, aerr
		}
		return NewStringDatum(fmt.Sprintf("(%s,%s)", name, formatPgLSN(end))), nil
	}
	end, err := ctx.ReplSlots.AdvancePhysical(name, moveto)
	if err != nil {
		var below *xlog.SlotAdvanceBelowMinimumError
		var inv *xlog.SlotInvalidatedError
		switch {
		case errors.As(err, &inv):
			return Datum{}, &ExecError{Code: "55000", Message: inv.Error(), Detail: inv.Detail()}
		case errors.As(err, &below):
			return Datum{}, &ExecError{Code: "55000", Message: below.Error()}
		case errors.Is(err, xlog.ErrSlotNotReserved):
			return Datum{}, &ExecError{Code: "55000",
				Message: fmt.Sprintf("replication slot \"%s\" cannot be advanced", name),
				Detail:  "This slot has never previously reserved WAL, or it has been invalidated."}
		case errors.Is(err, xlog.ErrSlotNotFound):
			return Datum{}, &ExecError{Code: "42704",
				Message: fmt.Sprintf("replication slot \"%s\" does not exist", name)}
		}
		return Datum{}, replSlotExecError(err, 0, "")
	}
	return NewStringDatum(fmt.Sprintf("(%s,%s)", name, formatPgLSN(end))), nil
}

// evalPgCopyReplicationSlot implements copy_replication_slot (slotfuncs.c):
//
//	pg_copy_logical_replication_slot(src name, dst name
//	    [, temporary boolean [, plugin name]]) → record (slot_name, lsn)
//	pg_copy_physical_replication_slot(src name, dst name
//	    [, temporary boolean]) → record (slot_name, lsn)
//
// The copy starts at the source's restart_lsn and keeps its xmins and
// confirmed flush position. A temporary copy is refused, as for the create
// functions (goopg has no session-owned slots). M0149-0039.
func evalPgCopyReplicationSlot(x *optimizer.FuncCall, slot SlotView, ctx *Context, logical bool) (Datum, error) {
	if len(x.Args) < 2 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: "copy of a replication slot requires a source and a destination name"}
	}
	if ctx.ReplSlots == nil {
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "replication slots are not configured on this server"}
	}
	srcD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	dstD, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if srcD.IsNull() || dstD.IsNull() {
		return NullDatum, nil // STRICT
	}
	temporary, err := replSlotBoolArg(x, 2, false, slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	plugin := ""
	if logical && len(x.Args) > 3 {
		pd, err := evalExprSlot(x.Args[3], slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		if pd.IsNull() {
			return NullDatum, nil
		}
		plugin = pd.StringValue()
	}
	repSlot, err := ctx.ReplSlots.Copy(srcD.StringValue(), dstD.StringValue(), logical, plugin)
	if err != nil {
		var ce *xlog.CopySlotError
		if errors.As(err, &ce) {
			return Datum{}, &ExecError{Code: ce.Code, Message: ce.Msg, Hint: ce.Hint}
		}
		return Datum{}, replSlotExecError(err, x.Pos(), "")
	}
	if temporary {
		// Checked after the source, as PG reads the argument only once the
		// source passed its checks; the copy is not kept.
		_ = ctx.ReplSlots.Drop(repSlot.Name)
		return Datum{}, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "temporary replication slots are not supported"}
	}
	if logical {
		DropReplSlotStats(repSlot.Name)
	}
	return NewStringDatum(fmt.Sprintf("(%s,%X/%X)", repSlot.Name, uint32(repSlot.RestartLSN>>32), uint32(repSlot.RestartLSN))), nil
}

// SyncReplicationSlotsFunc runs one slot synchronization pass against the
// primary (replication.SyncReplicationSlotsOnce). goopg start sets it on a
// standby; nil elsewhere. M0149-0072b.
var SyncReplicationSlotsFunc func(ctx context.Context) error

// evalPgSyncReplicationSlots is pg_sync_replication_slots() (slotfuncs.c):
// only a standby can synchronize its failover slots from the primary.
func evalPgSyncReplicationSlots(x *optimizer.FuncCall, ctx *Context) (Datum, error) {
	if !ctx.IsStandby {
		return Datum{}, &ExecError{Code: "55000", Message: "replication slots can only be synchronized to a standby server"}
	}
	if SyncReplicationSlotsFunc == nil {
		return Datum{}, &ExecError{Code: "0A000", Message: "replication slot synchronization is not configured on this server"}
	}
	if err := SyncReplicationSlotsFunc(context.Background()); err != nil {
		code := "XX000"
		if c, ok := err.(interface{ SQLState() string }); ok {
			code = c.SQLState()
		}
		return Datum{}, &ExecError{Code: code, Message: err.Error()}
	}
	return NewStringDatum(""), nil
}
