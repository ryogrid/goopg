package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// upsertOp executes `INSERT … ON CONFLICT (cols) DO {NOTHING |
// UPDATE SET … [WHERE …]}` (M0017-0003 — Stage A runtime). The
// planner has already (a) resolved the arbiter unique index, (b)
// resolved SET / WHERE expressions against a target+excluded scope
// where ColumnRef indices 0..N-1 reference the existing tuple and
// indices N..2N-1 reference the inserted tuple. This op consumes
// the planner state at runtime:
//
//  1. For each child row, build the target-shape inserted row.
//  2. Encode the conflict key from the inserted row's
//     OnConflict.ArbiterColumns slots.
//  3. Probe OnConflict.ArbiterIndex via btree.RangeScan; for each
//     matching ItemPointer, fetch the heap tuple and check
//     visibility under ctx.Snap. The first visible match is the
//     conflict tuple.
//  4. No conflict → writeHeapRow + insert (key → newPtr) into the
//     arbiter index so subsequent rows in the same statement see
//     the new entry.
//  5. Conflict + DO NOTHING → skip the row (no rowsAffected bump).
//  6. Conflict + DO UPDATE → build a 2N-wide merged tuple
//     (existing || inserted), evaluate UpdateWhere, then evaluate
//     each non-nil UpdateSet[i]; nil slots inherit existing[i].
//     Stamp xmax on the existing tuple, writeHeapRow the new
//     tuple, and insert (key → newPtr) into the arbiter index so
//     a future probe walks both old (dead, will be skipped via
//     visibility) and new (live) entries.
//
// Stage A scope:
//   - Conflict-key columns must not be modified by UpdateSet —
//     otherwise the index entry for the original key would point
//     at a tuple whose actual data has a different key, breaking
//     future probes. Enforced at Open() time so the runtime check
//     fires before any heap mutation.
//   - The arbiter is required for every shape except `ON CONFLICT
//     DO NOTHING` (the bare no-target form). The bare form is
//     handled as a plain insert in v0 — no other unique
//     constraints exist in v0 catalogs, so there's nothing to
//     check; this is consistent with upstream's "any unique
//     constraint" semantics narrowed to v0's single-constraint
//     reality.
//   - Indexes other than the arbiter are not maintained on
//     INSERT. This is a pre-existing v0 limitation that
//     M0017-0003 inherits — non-arbiter indexes are populated via
//     CREATE INDEX backfill.
type upsertOp struct {
	capture *transitionCapture

	// awaited is the row that findInProgressConflictKey found.
	awaited storage.ItemPointer

	leaves       routedLeaves
	plan         *optimizer.Insert
	updCols      map[string]bool // updateColumns' cache
	ctx          *Context
	child        Operator
	rowsAffected int64
	conflicts    *conflictCounts // for EXPLAIN ANALYZE
	done         bool
	// uncheckedInserted is uncheckedColumns for rows that are inserted.
	uncheckedInserted func(*catalog.Column) bool
	returned
	// arbiterTree is opened lazily on first conflict probe (or
	// first row insert when ArbiterIndex != nil) and kept across
	// the statement for cheap reuse. nil when ArbiterIndex is nil
	// (the bare DO NOTHING form). For partitioned targets, this
	// is swapped per-row to point at the routed leaf partition's
	// matching arbiter index (M0100-0005t).
	arbiterTree *nbtree.BTree
	// leafTrees caches per-leaf-partition arbiter btree handles so
	// multi-row UPSERTs over the same partition reuse a single
	// open tree.  Keyed by leaf table OID.  M0100-0005t.
	leafTrees map[uint32]*nbtree.BTree
	members   map[uint32]*dmlMember // the tables whose rows were updated
	// arbiterProbe is the arbiter check the current row passed, until its entry
	// is inserted (unique_insert.go); writeTbl is the table the row goes to.
	// M0149-0124.
	arbiterProbe uniqueProbe
	updateProbe  *uniqueProbe // the updated row's passed arbiter check
	immediateTbl *catalog.Table // passed checkArbitersImmediate
	writeTbl     *catalog.Table
	// specIndexKeys caches the non-arbiter index keys computed during the
	// speculative applyInsert for the current source row, keyed by index OID.
	// specInsertedLeaf is the leaf-ordered row those keys were computed from.
	// On the ON CONFLICT DO UPDATE retry, applyUpdate reuses a cached key when
	// the index's referenced base columns are unchanged from the speculative
	// row, so a side-effectful expression index (e.g. blurt_and_lock_*) is not
	// re-evaluated — mirroring PG's HOT update, which touches no index when no
	// indexed column changed. Both are reset per source row. M0100-0006b.
	specIndexKeys    map[uint32][]byte
	specInsertedLeaf Row
	// retTID is the TID RETURNING's `ctid` reads: the tuple this row's
	// insert or ON CONFLICT DO UPDATE just wrote. M0149-0001h1a84.
	retTID    storage.ItemPointer
	hasRetTID bool
	retOldTID storage.ItemPointer // of the version that was replaced
	foreignParts
}

// RowsAffected satisfies executor.RowCounter — for UPSERT, the
// upstream contract is "INSERT/UPDATE rows changed". DO NOTHING
// rows that hit a conflict do NOT bump the counter (mirrors
// upstream).
func (o *upsertOp) RowsAffected() int64 { return o.rowsAffected }

func newUpsertOp(p *optimizer.Insert, child Operator) *upsertOp {
	return &upsertOp{plan: p, child: child, conflicts: &conflictCounts{}}
}

func (o *upsertOp) Schema() optimizer.Schema {
	if len(o.plan.Returning) > 0 {
		return o.plan.ReturningSchema
	}
	return nil
}

// appendUpsertRetRow does what follows a stored row: the check option of a view, where
// ExecInsert and ExecUpdate check it, and RETURNING. It evaluates RETURNING expressions against the given row
// (inserted or updated, in target-table column order) and accumulates the
// result in o.retRows for streaming by Next(). No-op when RETURNING is absent.
func (o *upsertOp) appendUpsertRetRow(oldRow, row Row) error {
	if o.plan.ViewCheckQual != nil {
		if err := checkViewCheckOption(o.ctx, o.plan.ViewCheckQual, o.plan.ViewCheckNames, row); err != nil {
			return withFailingRow(o.ctx, err, o.plan.Table.Columns, row)
		}
	}
	if len(o.plan.Returning) == 0 {
		return nil
	}
	n, at := len(row), o.plan.OldNewAt
	row = withOldNew(o.ctx, row, at, oldRow, row, tidDatum(o.retTID, o.hasRetTID))
	if at > 0 && oldRow != nil {
		row[at+n] = tidDatum(o.retOldTID, true)
	}
	slot := returningSlot(row, o.retTID, o.hasRetTID)
	o.hasRetTID = false
	o.returns(o.ctx, o.plan.Table)
	retRow, err := evalReturning(o.ctx, o.plan.Returning, slot)
	if err != nil {
		return err
	}
	return o.add(retRow)
}

func (o *upsertOp) Open(ctx *Context) error {
	if err := checkXactReadOnlyTarget(ctx, "INSERT", o.plan.Table); err != nil {
		return err
	}
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "Insert requires storage handles in Context"}
	}
	if o.plan.OnConflict == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "upsertOp built without OnConflict plan"}
	}
	if err := refuseForeignTarget(ctx, optimizer.ForeignInsertRefused, o.plan.Table); err != nil {
		return err
	}
	o.ctx = ctx

	rel := ctx.Catalog.RelFileNode(o.plan.Table)
	if err := ctx.acquireRelLock(rel, lmgr.RowExclusiveLock); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	if err := o.child.Open(ctx); err != nil {
		return err
	}
	if o.plan.OnConflict.ArbiterIndex != nil {
		idxRel := ctx.Catalog.IndexRelFileNode(o.plan.OnConflict.ArbiterIndex)
		tree, err := openIndexBTree(ctx, o.plan.OnConflict.ArbiterIndex, idxRel)
		if err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		o.arbiterTree = tree
	}
	return nil
}

func (o *upsertOp) Close() error { return o.child.Close() }

// Next fires the statement-level triggers around the single processing
// pass (fireBSTriggers / fireASTriggers, nodeModifyTable.c; M0146-0076):
// BEFORE STATEMENT INSERT, then UPDATE for DO UPDATE; afterwards AFTER
// STATEMENT UPDATE, then INSERT.
func (o *upsertOp) Next() (TupleSlot, error) {
	return o.nextReturned(o.plan.ReturningSchema, o.insertWithTriggers)
}

func (o *upsertOp) insertWithTriggers() error {
	tbl := o.plan.Table
	if len(tbl.Triggers) == 0 {
		return o.insertRows()
	}
	doUpdate := o.plan.OnConflict != nil && o.plan.OnConflict.Action == optimizer.OnConflictActionUpdate
	var updCols map[string]bool
	if doUpdate {
		updCols = o.updateColumns()
	}
	if err := fireBeforeStatementTriggers(o.ctx, tbl, "insert", nil); err != nil {
		return err
	}
	if doUpdate {
		if err := fireBeforeStatementTriggers(o.ctx, tbl, "update", updCols); err != nil {
			return err
		}
	}
	events := []string{"insert"}
	if doUpdate {
		events = append(events, "update")
	}
	var err error
	if o.capture, err = captureTransitions(o.ctx, tbl, events...); err != nil {
		return err
	}
	if err := o.insertRows(); err != nil {
		return err
	}
	if doUpdate {
		if qerr := queueAfterStatementTriggers(o.ctx, tbl, "update", updCols); qerr != nil {
			return qerr
		}
	}
	return queueAfterStatementTriggers(o.ctx, tbl, "insert", nil)
}

// updateColumns is the DO UPDATE action's target column set, which decides
// whether a column-specific `UPDATE OF` trigger fires (M0146-0076).
func (o *upsertOp) updateColumns() map[string]bool {
	if o.updCols == nil && o.plan.OnConflict != nil {
		o.updCols = updateTargetColumns(o.plan.Table.Columns, o.plan.OnConflict.UpdateSet)
	}
	return o.updCols
}

func (o *upsertOp) insertRows() error {
	defer o.ctx.ownCommand()()
	parentRel := o.ctx.Catalog.RelFileNode(o.plan.Table)
	parentCols := o.plan.Table.Columns
	parentTree := o.arbiterTree
	isPartitioned := o.plan.Table.PartitionMethod != ""
	if isPartitioned {
		o.route = newForeignRouter(o.ctx, o.plan.Table, "insert", o.plan.Returning, o.plan.OldNewAt, o.plan.ViewCheckQual)
		if o.route != nil {
			o.route.opts.DoNothing = o.plan.OnConflict.Action == optimizer.OnConflictActionNothing
			o.route.opts.PrivilegeCheckRole, o.route.opts.PrivilegeCheckRoleSet = o.plan.CheckRole, o.plan.CheckRoleSet
		}
	}
	nextSourceRow:
	for {
		srcSlot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		src := slotRow(srcSlot)
		// Reorder source row → target column order via plan.ColumnIndex.
		inserted := make(Row, len(parentCols))
		for i := range parentCols {
			inserted[i] = NullDatum
		}
		for srcIdx, tgtIdx := range o.plan.ColumnIndex {
			inserted[tgtIdx] = src[srcIdx]
		}
		// Parity with the plain-insert path (operators_storage.go): fill
		// DEFAULT expressions and auto-generate SERIAL/IDENTITY values for
		// target columns the INSERT did not provide, BEFORE arbiter probing
		// and partition routing — upstream's ON CONFLICT insertion is a
		// normal ExecInsert, so defaults/serials apply identically. This
		// sibling path previously skipped both, leaving NULL bigserial ids
		// on every `INSERT ... ON CONFLICT`-inserted row (root-0020).
		upsertMissing := make([]bool, len(parentCols))
		for i := range upsertMissing {
			upsertMissing[i] = true
		}
		for _, tgtIdx := range o.plan.ColumnIndex {
			upsertMissing[tgtIdx] = false
		}
		if o.uncheckedInserted == nil {
			o.uncheckedInserted = uncheckedColumns(parentCols, o.plan.Uncertain, upsertMissing)
		}
		if err := fillMissingDefaults(o.ctx, o.plan.Table, inserted, upsertMissing); err != nil {
			return err
		}
		if err := autoGenerateSerialValues(o.ctx, o.plan.Table, parentCols, inserted, upsertMissing); err != nil {
			return err
		}
		// Assignment coercion, as plain INSERT does: range checks, typed
		// literals, the numeric(p,s) typmod (M0146-0087; sibling of
		// insertOp.Next).
		if err := coerceAssigned(parentCols, inserted, func(i int) bool { return !upsertMissing[i] }, o.ctx, o.plan.Pos(), func(i int) optimizer.Expr {
			return assignedBy(o.plan, o.child, i)
		}); err != nil {
			return err
		}
		if err := applyDefaultNumericTypmods(parentCols, inserted, upsertMissing, o.ctx, o.plan.Pos()); err != nil {
			return err
		}
		// Clear the speculative-insert index-key cache so a later source row
		// that conflicts directly (no speculative insert) cannot wrongly reuse
		// a prior row's keys. applyInsert repopulates it. M0100-0006b.
		o.specIndexKeys = nil
		o.specInsertedLeaf = nil

		// M0100-0005t: partition routing for INSERT … ON CONFLICT.  When
		// the target is partitioned, route the row to a leaf and swap
		// the arbiter tree to the leaf's matching unique/PK index.  The
		// parent's arbiter index is empty (writes go to leaves), so
		// probing it would miss every live duplicate.
		rel := parentRel
		cols := parentCols
		writeTbl := o.plan.Table
		// partLeaf is set when we route to a leaf with a different column
		// order from the parent; used for row remapping below. M0097-0028.
		var partLeaf *catalog.Table
		if o.route != nil {
			leaf, err := o.route.foreignLeafFor(inserted)
			if err != nil {
				return err
			}
			if leaf != nil {
				if !o.route.opts.DoNothing {
					return refuseForeignTarget(o.ctx, optimizer.ForeignInsertRefused, leaf)
				}
				if err := o.route.insert(leaf, inserted, o.stored(leaf, o.plan.ViewCheckQual, o.plan.ViewCheckNames, len(o.plan.Returning) > 0,
					func(row Row, tid storage.ItemPointer, has bool) error {
						o.retTID, o.hasRetTID = tid, has
						return o.appendUpsertRetRow(nil, row)
					})); err != nil {
					return err
				}
				continue
			}
		}
		if isPartitioned {
			leaf, leafTree, ferr := o.routeAndOpenLeaf(inserted)
			if ferr != nil {
				return ferr
			}
			if leaf == nil {
				return (&ExecError{Code: "23514", Pos: o.plan.Pos(),
					Message: fmt.Sprintf("no partition of relation %q found for row", o.plan.Table.Name)}).aboutTable(o.plan.Table)
			}
			rel = o.ctx.Catalog.RelFileNode(leaf)
			cols = leaf.Columns
			writeTbl = leaf
			o.retFrom = leaf
			o.arbiterTree = leafTree
			// Track the leaf when its column order differs from the parent.
			// insertOp uses remapRowForPartition; we must do the same.
			virtual, err := virtualThrough(o.ctx, o.plan.Table, leaf.Columns)
			if err != nil {
				return err
			}
			if len(virtual) > 0 || !partitionColOrderMatches(parentCols, leaf.Columns) {
				partLeaf = leaf
			}
		}

		// insertedForLeaf: inserted row in leaf column order (for heap writes).
		// For non-partitioned or same-order partitions this is the same slice.
		insertedForLeaf := inserted
		if partLeaf != nil {
			insertedForLeaf = remapRowForPartition(parentCols, partLeaf.Columns, inserted)
		}

		// Fire BEFORE INSERT trigger inline — PG fires BEFORE triggers per-row
		// before the conflict probe, so BEFORE INSERT NOTICEs appear before any
		// lock wait (M0100-0011).
		if len(writeTbl.Triggers) > 0 {
			ret, ok, err := beforeInsertInPartition(o.ctx, writeTbl, insertedForLeaf, o.route.flush)
			if err != nil {
				return err
			}
			if !ok {
				continue // BEFORE INSERT returned NULL — skip the row
			}
			insertedForLeaf = ret
			if partLeaf != nil {
				inserted = remapRowForPartition(partLeaf.Columns, parentCols, insertedForLeaf)
			} else {
				inserted = insertedForLeaf
			}
		}

		// ExecInsert computes them after the BEFORE triggers and before the probe:
		// EXCLUDED shows them. ON CONFLICT stored NULL.
		if err := computeStoredGenerated(o.ctx, writeTbl, cols, insertedForLeaf); err != nil {
			return err
		}
		if partLeaf != nil {
			if inserted, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, insertedForLeaf); err != nil {
				return err
			}
		}

		// A row that violates a constraint is an error even if it conflicts (ExecInsert).
		if err := checkRoutedRow(o.ctx, o.plan.Table, writeTbl, insertedForLeaf); err != nil {
			return err
		}
		if err := checkRowConstraintsForWrite(o.ctx, o.plan.Table, writeTbl, cols, insertedForLeaf, o.uncheckedInserted); err != nil {
			return err
		}

		// probeArbiterWaiting calls encodeArbiterKey with o.plan.Table (parent)
		// columns and reads inserted[parent_col_ord]. Always pass parent-order
		// inserted for key encoding; conflictRow is decoded in leaf order (cols).
		o.writeTbl = writeTbl
		// A row that a trigger or a function of this statement wrote is this
		// transaction's own, not one to wait for.
		if o.ctx.Tx.XID == storage.InvalidTransactionID && o.ctx.TxnMgr != nil &&
			(o.plan.OnConflict.Action == optimizer.OnConflictActionUpdate || o.ctx.TxnMgr.XIDOfHandle(o.ctx.Tx.Handle) != storage.InvalidTransactionID) {
			if err := o.ctx.MaterializeWriterXID(); err != nil {
				return err
			}
		}
		var (
			arbiterKey  []byte
			conflictPtr storage.ItemPointer
			conflictRow Row
			conflicted  bool
		)
		if err := o.checkArbitersImmediate(writeTbl); err != nil {
			return err
		}
	probe:
		arbiterKey, conflictPtr, conflictRow, conflicted, err = o.probeArbiterWaiting(rel, cols, inserted)
		if err != nil {
			return err
		}
		// M0119-0004 follow-up: NULLS NOT DISTINCT arbiter. A NULL conflict-key
		// column yields a nil arbiter key (NULLs distinct by default), so the
		// key probe above reports no conflict; for an NND arbiter index NULLs
		// collide, so fall back to a heap scan to find the duplicate NULL row.
		// probeArbiterNND resolves key columns by name against cols and reads the
		// candidate at the matching ordinal, so the row must share cols' order:
		// pass insertedForLeaf (leaf-order on a reordered partition leaf, == the
		// parent-order inserted on every non-reordered path). The returned
		// conflictRow is decoded in cols (leaf) order, matching the key-probe
		// path, so the downstream partLeaf leaf→parent remap stays correct.
		if !conflicted {
			nndPtr, nndRow, nndFound, nerr := o.probeArbiterNND(rel, writeTbl, cols, insertedForLeaf)
			if nerr != nil {
				return nerr
			}
			if nndFound {
				conflicted = true
				conflictPtr = nndPtr
				conflictRow = nndRow
			}
		}
		if !conflicted {
			specPtr, conflict, ierr := o.applyInsert(rel, writeTbl, cols, insertedForLeaf, inserted)
			// Release the speculative token regardless of conflict outcome. M0100-0006b.
			globalSpecReg.SettleSpec(o.ctx.Tx.XID)
			if ierr != nil {
				return ierr
			}
			if conflict != nil {
				// Another session inserted the key since the probe. Cancel our
				// row, if it was written, and handle the conflict below.
				if specPtr.Offset != 0 {
					if cerr := o.cancelSpeculativeRow(rel, cols, specPtr); cerr != nil {
						return cerr
					}
				}
				if conflict.otherIndex {
					o.conflicts.rows++
					continue // bare DO NOTHING: skip the row
				}
				if o.plan.OnConflict.Action == optimizer.OnConflictActionNothing {
					if _, _, open := o.findInProgressConflictKey(rel, arbiterKey); open {
						// The other transaction may still roll back, and then the
						// row is inserted: the probe waits for it.
						goto probe
					}
				}
				conflicted = true
				conflictPtr = conflict.ptr
				conflictRow = conflict.row
			} else {
				if err := o.capture.add(o.ctx, "insert", writeTbl, nil, insertedForLeaf); err != nil {
					return err
				}
				if err := queueAfterRowEvent(o.ctx, writeTbl, "insert", nil, insertedForLeaf, nil, fkCheckOf(o.ctx, o.plan.Table, writeTbl, specPtr, nil, inserted, o.plan.Table.ForeignKeys)); err != nil {
					return err
				}
				if err := o.appendUpsertRetRow(nil, inserted); err != nil {
					return err
				}
				o.rowsAffected++
				continue
			}
		}
		o.conflicts.rows++
		switch o.plan.OnConflict.Action {
		case optimizer.OnConflictActionNothing:
			// PostgreSQL's conflict-nothing path evaluates the arbiter expression
			// twice: once as ExecBuildArbiterKey and once as the btree-insert
			// expression evaluation inside ExecCheckIndexConstraints. Both produce
			// NOTICEs for side-effectful helpers like blurt_and_lock_*. The Phase B
			// call in applyInsert used a pre-computed key (no re-eval), so we
			// compensate with two explicit calls here.
			for range 2 {
				if _, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos()); err != nil {
					return err
				}
			}
			// Skip silently — RowsAffected does NOT bump.
		case optimizer.OnConflictActionUpdate:
			// ExecBuildArbiterKey equivalent: re-evaluate the arbiter expression
			// once at DO UPDATE entry. For expression-based arbiters this produces
			// 2 NOTICEs (blurt_and_lock_* tests). For column-based arbiters it is a
			// no-op (no side-effectful evaluation). Mirrors PG's ExecBuildArbiterKey
			// call in ExecOnConflictUpdate.
			if o.plan.OnConflict.ArbiterIndex != nil {
				if _, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos()); err != nil {
					return err
				}
			}
			// When the leaf has different column order, conflictRow is in leaf
			// order. evalUpdate expects both rows in parent column order (the
			// UpdateSet expressions are planned against the parent schema).
			evalConflictRow := conflictRow
			if partLeaf != nil {
				if evalConflictRow, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, conflictRow); err != nil {
					return err
				}
			}
			// rowChanged: another transaction updated or deleted the conflicting
			// row after it was read.
			rowChanged := false
			for {
				if err := o.checkSecondTime(rel, conflictPtr); err != nil {
					return err
				}
				if needsDetoast(conflictRow) {
					if conflictRow, err = DetoastRow(o.ctx, rel, cols, conflictRow); err != nil {
						return err
					}
					evalConflictRow = conflictRow
					if partLeaf != nil {
						if evalConflictRow, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, conflictRow); err != nil {
							return err
						}
					}
				}
				updated, skip, err := o.evalUpdate(evalConflictRow, inserted, conflictPtr)
				if err != nil {
					return err
				}
				if skip {
					o.conflicts.filtered++
					continue nextSourceRow
				}
				inProgressXID, isInFlightInsert, hasInProgress := o.findInProgressConflictKey(rel, arbiterKey)
				if hasInProgress || rowChanged {
					rowChanged = false
					// The conflicting tuple is still owned by another live xact. Re-run
					// the arbiter expression once more, then wait and re-probe with the
					// already-computed key so completion stays blocked until the other
					// transaction settles.
					if _, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos()); err != nil {
						return err
					}
					qctx := o.ctx.Ctx
					if qctx == nil {
						qctx = context.Background()
					}
					// M0100-0006b: if the conflicting XID is still in speculative
					// insertion mode, wait for the spec token to be settled before
					// waiting on the transaction itself. This maps to PG's
					// SpeculativeInsertionLockAcquire / ShareLock path.
					if isInFlightInsert {
						waited, serr := globalSpecReg.WaitForSpecToken(qctx, inProgressXID, o.ctx.backendPID(), o.ctx.Tx.XID)
						if serr != nil {
							return statementCanceled(serr)
						}
						if waited {
							// Re-run arbiter expression after spec token released.
							if _, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos()); err != nil {
								return err
							}
						}
					}
					if o.ctx.TxnMgr != nil && hasInProgress {
						globalSpecReg.RegisterXIDWait(o.ctx.backendPID(), o.ctx.Tx.XID, inProgressXID)
						err := waitForXact(o.ctx, inProgressXID, &lockWait{waitInsertIndex, o.awaited, rel})
						globalSpecReg.DeregisterXIDWait(o.ctx.Tx.XID)
						if err != nil {
							return err
						}
					}
					if isInFlightInsert && o.ctx.Tx.Isolation != transam.IsolationReadCommitted {
						if o.ctx.TxnMgr != nil && !o.ctx.TxnMgr.HasAbortedXID(inProgressXID) {
							return &ExecError{
								Code:    "40001",
								Pos:     o.plan.Pos(),
								Message: "could not serialize access due to concurrent update",
							}
						}
					}
					if o.ctx.TxnMgr != nil && o.ctx.Tx.Handle != 0 {
						if snap, serr := o.ctx.TxnMgr.SnapshotFor(o.ctx.Tx); serr == nil {
							o.ctx.Snap = snap.Clone()
						}
					}
					o.beginArbiterProbe(arbiterKey)
					conflictPtr, conflictRow, conflicted, err = o.probeArbiterByKey(rel, cols, arbiterKey)
					if err != nil {
						return err
					}
					if !conflicted {
						retryPtr, conflict, aerr := o.applyInsert(rel, writeTbl, cols, insertedForLeaf, inserted)
						globalSpecReg.SettleSpec(o.ctx.Tx.XID)
						if aerr != nil {
							return aerr
						}
						if conflict != nil {
							if retryPtr.Offset != 0 {
								if cerr := o.cancelSpeculativeRow(rel, cols, retryPtr); cerr != nil {
									return cerr
								}
							}
							conflictPtr = conflict.ptr
							conflictRow = conflict.row
							conflicted = true
							evalConflictRow = conflictRow
							if partLeaf != nil {
								if evalConflictRow, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, conflictRow); err != nil {
									return err
								}
							}
							continue
						}
						if err := o.capture.add(o.ctx, "insert", writeTbl, nil, insertedForLeaf); err != nil {
							return err
						}
						if err := queueAfterRowEvent(o.ctx, writeTbl, "insert", nil, insertedForLeaf, nil, fkCheckOf(o.ctx, o.plan.Table, writeTbl, retryPtr, nil, inserted, o.plan.Table.ForeignKeys)); err != nil {
							return err
						}
						if err := o.appendUpsertRetRow(nil, inserted); err != nil {
							return err
						}
						o.rowsAffected++
						o.conflicts.rows--
						continue nextSourceRow
					}
					// Update evalConflictRow for the re-probed conflict row.
					evalConflictRow = conflictRow
					if partLeaf != nil {
						if evalConflictRow, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, conflictRow); err != nil {
							return err
						}
					}
					continue
				}
				// updated is in parent column order (from evalUpdate).
				// For heap writes, it is remapped below when column order differs.
				// DO UPDATE SET values take the column type and typmod, as a
				// plain UPDATE's do (M0146-0087).
				setNames := o.updateColumns()
				if cerr := coerceRowForConstraintChecks(parentCols, updated, func(i int) bool {
					return i < len(parentCols) && setNames[parentCols[i].Name]
				}, o.ctx, o.plan.Pos()); cerr != nil {
					return cerr
				}
				updatedForLeaf := updated
				if partLeaf != nil {
					updatedForLeaf = remapRowForPartition(parentCols, partLeaf.Columns, updated)
				}
				// Fire BEFORE UPDATE trigger per-row before applying the update (M0100-0011).
				if tableHasTrigger(writeTbl, "before", "update", true) {
					// The trigger has to see the row that is updated after it.
					t := o.conflictTarget(rel, cols, conflictPtr)
					st, failed, latest, err := t.lock()
					if err != nil {
						return err
					}
					gone, err := t.found(st, failed, "updated")
					if err != nil {
						return err
					}
					if gone && st == tmSelfModified {
						continue nextSourceRow // as errConflictRowDone
					}
					if gone || latest != nil {
						rowChanged = true
						continue
					}
					ret, ok, err := fireTriggersCols(o.ctx, writeTbl, "before", "update", conflictRow, updatedForLeaf, o.updateColumns())
					if err != nil {
						return err
					}
					if !ok {
						continue nextSourceRow
					}
					updatedForLeaf = ret
					if partLeaf != nil {
						updated = remapRowForPartition(partLeaf.Columns, parentCols, updatedForLeaf)
					} else {
						updated = updatedForLeaf
					}
				}
				if err := computeStoredGenerated(o.ctx, writeTbl, cols, updatedForLeaf); err != nil {
					return err
				}
				if partLeaf != nil {
					if updated, err = rowOfParent(o.ctx, o.plan.Table, partLeaf.Columns, updatedForLeaf); err != nil {
						return err
					}
				}
				if err := checkPartitionConstraint(o.ctx, writeTbl, cols, updatedForLeaf, nil); err != nil {
					// ExecCrossPartitionUpdate
					if e, ok := err.(*ExecError); ok && e.Code == "23514" {
						err = &ExecError{Code: "0A000", Message: "invalid ON UPDATE specification",
							Detail: "The result tuple would appear in a different partition than the original tuple."}
					}
					return err
				}
				m := o.member(writeTbl, rel)
				if err := o.applyUpdate(rel, writeTbl, cols, conflictPtr, conflictRow, updatedForLeaf, updated); err != nil {
					if errors.Is(err, errConflictRowDone) {
						continue nextSourceRow
					}
					if !errors.Is(err, errConflictRowChanged) {
						return err
					}
					if o.ctx.Tx.Isolation != transam.IsolationReadCommitted {
						return &ExecError{Code: "40001", Pos: o.plan.Pos(),
							Message: "could not serialize access due to concurrent update"}
					}
					rowChanged = true
					continue
				}
				fk := fkCheckOf(o.ctx, o.plan.Table, writeTbl, o.retTID, evalConflictRow, updated, o.plan.Table.ForeignKeys)
				if m.referenced(o.ctx) {
					fk = fk.withAction(writeTbl, conflictRow, updatedForLeaf)
				}
				if err := o.capture.add(o.ctx, "update", writeTbl, conflictRow, updatedForLeaf); err != nil {
					return err
				}
				if err := queueAfterRowEvent(o.ctx, writeTbl, "update", conflictRow, updatedForLeaf, o.updateColumns(), fk); err != nil {
					return err
				}
				o.retOldTID = conflictPtr
				if err := o.appendUpsertRetRow(evalConflictRow, updated); err != nil {
					return err
				}
				o.rowsAffected++
				continue nextSourceRow
			}
		default:
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf("unexpected OnConflictAction %d", o.plan.OnConflict.Action)}
		}
	}
	if o.route != nil {
		n, err := o.route.finish()
		if err != nil {
			return err
		}
		o.rowsAffected += n
	}
	// Restore parent's tree handle so Close() releases a stable resource.
	o.arbiterTree = parentTree
	return nil
}

// routeAndOpenLeaf finds the partition leaf that the row maps to and
// returns the leaf table plus a cached btree handle for the leaf's
// arbiter index (the unique/primary index whose column list matches
// o.plan.OnConflict.ArbiterIndex).  Returns (nil, nil, nil) when the
// row does not map to any partition.  M0100-0005t.
func (o *upsertOp) routeAndOpenLeaf(inserted Row) (*catalog.Table, *nbtree.BTree, error) {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil, nil, nil
	}
	leaf, leafErr := routeToPartition(o.plan.Table, inserted, im, o.ctx)
	if leafErr != nil {
		return nil, nil, leafErr
	}
	if err := o.leaves.lock(o.ctx, o.plan.Table, leaf); err != nil {
		return nil, nil, err
	}
	if o.leafTrees == nil {
		o.leafTrees = make(map[uint32]*nbtree.BTree)
	}
	if tree, hit := o.leafTrees[leaf.OID]; hit {
		return leaf, tree, nil
	}
	leafIdx := o.resolveLeafArbiter(leaf, o.plan.OnConflict.ArbiterIndex)
	if leafIdx == nil {
		// No matching arbiter on the leaf — leave tree nil so probe
		// short-circuits as "no entries"; applyInsert falls through
		// to writeHeapRowReturning + index maintenance no-op.
		o.leafTrees[leaf.OID] = nil
		return leaf, nil, nil
	}
	idxRel := o.ctx.Catalog.IndexRelFileNode(leafIdx)
	tree, err := openIndexBTree(o.ctx, leafIdx, idxRel)
	if err != nil {
		return nil, nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}
	o.leafTrees[leaf.OID] = tree
	return leaf, tree, nil
}

// arbiterIndexOIDOn is the OID of the index on tbl that maintainArbiter
// writes: the planner's arbiter itself, or — when the row was routed to a
// leaf partition (routeAndOpenLeaf swaps arbiterTree to the leaf's matching
// index) — that leaf index. The non-arbiter maintenance skips it; skipping
// the parent's OID instead filed every routed ON CONFLICT row twice in the
// leaf's arbiter index, and an index scan then returned the row twice
// (isolation partition-key-update-2/3; M0148-0001c3a10 slice 6). 0 when there
// is no arbiter, or the leaf has no matching index (nothing was written).
func (o *upsertOp) arbiterIndexOIDOn(tbl *catalog.Table) uint32 {
	if idx := o.arbiterIndexOn(tbl); idx != nil {
		return idx.OID
	}
	return 0
}

func (o *upsertOp) arbiterIndexOn(tbl *catalog.Table) *catalog.Index {
	if o.plan.OnConflict == nil || o.plan.OnConflict.ArbiterIndex == nil {
		return nil
	}
	if tbl == nil || o.plan.Table == nil || tbl.OID == o.plan.Table.OID {
		return o.plan.OnConflict.ArbiterIndex
	}
	return o.resolveLeafArbiter(tbl, o.plan.OnConflict.ArbiterIndex)
}

// checkArbitersImmediate is ExecCheckIndexConstraints' refusal of deferrable
// constraints: of the arbiter, or of all if the statement names none.
func (o *upsertOp) checkArbitersImmediate(tbl *catalog.Table) error {
	if o.immediateTbl == tbl || o.ctx.Catalog == nil {
		return nil
	}
	oc := o.plan.OnConflict
	arbiters := []*catalog.Index{oc.ArbiterIndex, oc.ExclusionArbiter}
	if oc.AllArbiters {
		arbiters = o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	}
	for _, idx := range arbiters {
		if idx != nil && (idx.Unique || idx.Primary || idx.IsExclusion) && !idx.IsImmediate() {
			return (&ExecError{Code: "55000", Message: "ON CONFLICT does not support deferrable unique constraints/exclusion constraints as arbiters"}).aboutConstraint(tbl, idx.Name)
		}
	}
	o.immediateTbl = tbl
	return nil
}

// upsertConflict is a conflict found while the row was being inserted: the row
// holding the arbiter key, or (otherIndex) a key of another unique index under a
// bare DO NOTHING.
type upsertConflict struct {
	ptr        storage.ItemPointer
	row        Row
	otherIndex bool
}

// errConflictRowChanged: the row to update was updated or deleted by another
// transaction since it was read.
var errConflictRowChanged = errors.New("conflicting row changed")

// errConflictRowDone: a WITH query that the SET list reads has updated the row, and
// ExecUpdate leaves it alone.
var errConflictRowDone = errors.New("conflicting row updated by this command")

// insertArbiterEntry files the row's entry in the arbiter index under the
// key's stripe lock and reports whether another entry for the key may have been
// inserted since the probe. Only then can the row conflict, and the caller
// searches the index again once the row's other entries are in, as PG checks
// a speculative insertion after ExecInsertIndexTuples.
func (o *upsertOp) insertArbiterEntry(entryKey []byte, ptr storage.ItemPointer) (raced bool, err error) {
	st := o.arbiterProbe.stripe
	if st == nil {
		return true, o.insertArbiterKey(entryKey, ptr)
	}
	st.mu.Lock()
	raced = st.gen.Load() != o.arbiterProbe.gen
	err = o.insertArbiterKey(entryKey, ptr)
	st.gen.Add(1)
	st.mu.Unlock()
	return raced, err
}

// resolveLeafArbiter finds the leaf-partition index whose column list
// (and primary/unique flag) matches the parent's planner-resolved
// arbiter index.  M0100-0005t.
func (o *upsertOp) resolveLeafArbiter(leaf *catalog.Table, parentIdx *catalog.Index) *catalog.Index {
	if parentIdx == nil || o.ctx.Catalog == nil {
		return nil
	}
	for _, idx := range o.ctx.Catalog.IndexesOnTable(leaf, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if parentIdx.Primary && !idx.Primary || idx.IsExclusion != parentIdx.IsExclusion || idx.ExclusionOp != parentIdx.ExclusionOp ||
			!idx.Primary && !idx.Unique && !idx.IsExclusion {
			continue
		}
		if len(idx.Columns) != len(parentIdx.Columns) {
			continue
		}
		ok := true
		for i := range idx.Columns {
			if idx.Columns[i] != parentIdx.Columns[i] {
				ok = false
				break
			}
		}
		if ok {
			return idx
		}
	}
	return nil
}

// probeArbiter looks up the inserted row's conflict key in the
// arbiter index, returns the first visible heap tuple (if any) as
// the conflicting row, and the ItemPointer that addresses it.
//
// Returns (ptr, existingRow, true, nil) on conflict;
// (_, nil, false, nil) on no conflict;
// (_, _, _, err) on storage / btree errors.
//
// Invisible (dead/aborted) tuples that the index still references
// are skipped — this is essential because UPSERT writes new
// tuples and inserts duplicate index entries, so historical dead
// versions may still be reachable via the same key.
func (o *upsertOp) probeArbiter(rel storage.RelFileNode, cols []catalog.Column, inserted Row) ([]byte, storage.ItemPointer, Row, bool, error) {
	if o.arbiterTree == nil {
		return nil, storage.ItemPointer{}, nil, false, nil
	}
	key, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos())
	if err != nil {
		return nil, storage.ItemPointer{}, nil, false, err
	}
	if key == nil {
		// NULLs in conflict-key columns never collide per
		// upstream semantics — DO NOTHING / DO UPDATE both fall
		// through to a plain insert.
		return nil, storage.ItemPointer{}, nil, false, nil
	}
	ptr, row, found, err := o.probeArbiterByKey(rel, cols, key)
	if err != nil {
		return nil, storage.ItemPointer{}, nil, false, err
	}
	return key, ptr, row, found, nil
}

// probeArbiterByKey sees what _bt_check_unique does with a dirty snapshot: the
// changes of this command too, and what was committed after the snapshot.
func (o *upsertOp) probeArbiterByKey(rel storage.RelFileNode, cols []catalog.Column, key []byte) (storage.ItemPointer, Row, bool, error) {
	return o.probeSpeculativeConflict(rel, cols, key, storage.InvalidTransactionID)
}

// probeArbiterNND handles the NULLS NOT DISTINCT arbiter case for an index
// without entries for NULLs (probeKeepsNulls).  When a
// conflict-key column of the proposed row is NULL, encodeArbiterKey returns a
// nil key because the default (NULLS DISTINCT) semantics treat NULLs as never
// colliding — so a plain INSERT … ON CONFLICT would wrongly insert a duplicate
// NULL row.  For a NULLS NOT DISTINCT arbiter index NULLs DO collide, so we
// fall back to a heap scan (checkNullsNotDistinctViaHeapScan, the same matcher
// the plain INSERT/UPDATE unique check uses) that finds an existing live row
// with the identical NULL/value key pattern and returns its ItemPointer plus
// decoded row, so DO NOTHING skips and DO UPDATE targets it.
//
// Scope: cols and the passed row must share column order. The caller passes the
// leaf-ordered candidate (insertedForLeaf), so this works on a reordered
// partition leaf (cols/tbl are the leaf's, in leaf order) as well as every
// non-reordered path. found=false (the caller proceeds with a plain insert) when
// the arbiter index is not NND, no key column is NULL, or no live duplicate exists.
func (o *upsertOp) probeArbiterNND(rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, inserted Row) (storage.ItemPointer, Row, bool, error) {
	idx := o.plan.OnConflict.ArbiterIndex
	if idx == nil || !idx.NullsNotDistinct || o.ctx.probeKeepsNulls(idx) {
		return storage.ItemPointer{}, nil, false, nil
	}
	if !rowHasNullKeyColumn(idx, cols, inserted) {
		// No NULL key column — the normal key probe above already covered it.
		return storage.ItemPointer{}, nil, false, nil
	}
	ptr, ok, err := checkNullsNotDistinctViaHeapScan(o.ctx, tbl, idx, cols, inserted, rel)
	if err != nil || !ok {
		return storage.ItemPointer{}, nil, false, err
	}
	// Decode the conflicting tuple so DO UPDATE can target it.
	slot, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
	if err != nil {
		return storage.ItemPointer{}, nil, false, err
	}
	slot.RLock()
	tuple, terr := storage.PageGetHeapTuple(slot.Page(), ptr.Offset)
	slot.RUnlock()
	o.ctx.Pool.Unpin(slot)
	if terr != nil {
		return storage.ItemPointer{}, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: terr.Error()}
	}
	row, derr := o.ctx.decodeHeapTuple(cols, tuple)
	if derr != nil {
		return storage.ItemPointer{}, nil, false, derr
	}
	return ptr, row, true, nil
}

// probeArbiterWaiting wraps probeArbiter with row-wait semantics:
// if a non-visible tuple from an in-progress transaction is found,
// block until that transaction commits or aborts, then re-probe.
// This implements the "speculative insert" blocking that makes
// INSERT … ON CONFLICT produce correct <waiting ...> output in
// concurrent isolation tests.
func (o *upsertOp) probeArbiterWaiting(rel storage.RelFileNode, cols []catalog.Column, inserted Row) ([]byte, storage.ItemPointer, Row, bool, error) {
	for {
		// First look for an in-progress transaction that could change
		// the probe outcome (in-flight insert with our key, or
		// in-flight delete of a visible match). If one exists, wait
		// for it to settle and re-probe under a fresh snapshot.
		inProgressXID, isInFlightInsert, hasInProgress, arbKey := o.findInProgressConflict(rel, inserted)
		if !hasInProgress {
			ptr, row, found, err := o.probeArbiterByKey(rel, cols, arbKey); return arbKey, ptr, row, found, err
		}
		if err := waitForXact(o.ctx, inProgressXID, &lockWait{waitInsertIndex, o.awaited, rel}); err != nil {
			// "No conflict" would store a second row with the key: applyInsert
			// does not check the arbiter index again.
			return nil, storage.ItemPointer{}, nil, false, err
		}
		// M0100-0005x: under RR / SERIALIZABLE, if the in-flight conflict
		// was an INSERT (Case 1 — xmin in-progress) and the inserter
		// committed, the resulting unique conflict is invisible to our
		// frozen snapshot.  Upstream `_bt_check_unique` (via DirtySnapshot)
		// sees the row and aborts the inserter with 40001 rather than
		// silently proceeding with a duplicate or silently skipping.
		// Case 2 (in-flight delete on a visible row) does NOT raise —
		// the deletion clears the apparent conflict, INSERT proceeds.
		if isInFlightInsert && o.ctx.Tx.Isolation != transam.IsolationReadCommitted {
			if o.ctx.TxnMgr != nil && !o.ctx.TxnMgr.HasAbortedXID(inProgressXID) {
				return nil, storage.ItemPointer{}, nil, false, &ExecError{
					Code:    "40001",
					Pos:     o.plan.Pos(),
					Message: "could not serialize access due to concurrent update",
				}
			}
		}
		if o.ctx.TxnMgr != nil && o.ctx.Tx.Handle != 0 {
			if snap, serr := o.ctx.TxnMgr.SnapshotFor(o.ctx.Tx); serr == nil {
				o.ctx.Snap = snap.Clone()
			}
		}
	}
}

// findInProgressConflict scans the arbiter index for a tuple whose xmin
// is from a currently in-progress transaction (not yet committed/aborted).
// Returns the in-progress XID, whether it's a Case 1 insert, and true if
// found; (0, false, false) otherwise.  The pre-computed arbiter key is also
// returned so callers can reuse it in probeArbiterByKey without a second
// encodeArbiterKey evaluation (important for side-effectful arbiter
// expressions like blurt_and_lock_*).
func (o *upsertOp) findInProgressConflict(rel storage.RelFileNode, inserted Row) (xid storage.TransactionID, isInFlightInsert bool, found bool, arbiterKey []byte) {
	if o.arbiterTree == nil || o.ctx == nil {
		return 0, false, false, nil
	}
	key, err := o.ctx.arbiterProbeKey(o.plan.OnConflict, o.plan.Table, inserted, o.plan.Pos())
	if err != nil || key == nil {
		return 0, false, false, nil
	}
	o.beginArbiterProbe(key)
	xid, isInsert, ok := o.findInProgressConflictKey(rel, key)
	return xid, isInsert, ok, key
}

// beginArbiterProbe notes the counter of the arbiter key's stripe before the
// arbiter index is searched.
func (o *upsertOp) beginArbiterProbe(key []byte) {
	if idx := o.arbiterIndexOn(o.writeTbl); idx != nil && key != nil {
		o.arbiterProbe = beginUniqueProbe(o.ctx, idx, o.writeTbl.Columns, key)
	}
}

func (o *upsertOp) findInProgressConflictKey(rel storage.RelFileNode, key []byte) (xid storage.TransactionID, isInFlightInsert bool, found bool) {
	if o.arbiterTree == nil || o.ctx == nil || key == nil {
		return 0, false, false
	}
	// The rows of this transaction's subtransactions are its own.
	own := o.ctx.isOwnXID
	var (
		foundXID storage.TransactionID
		case1    bool
	)
	_ = o.arbiterTree.RangeScan(key, key, func(_ []byte, ptr storage.ItemPointer) (bool, error) {
		slot, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
		if err != nil {
			return false, err
		}
		slot.RLock()
		// The index entry references the update-chain ROOT — a committed
		// HOT update leaves the root dead while the live tuple sits deeper
		// in the chain, so the in-progress checks run per member in chain
		// order (M0143-0010).
		stop := false
		eachHeapChainMember(slot.Page(), ptr.Offset, func(tuple storage.HeapTuple, at uint16) bool {
			xmin := tuple.Header.Xmin
			xmax := tuple.Header.Xmax
			// Case 1: in-flight insert (xmin still active, not us). Use the live
			// manager active-set (not the snapshot InProgress list) so we also
			// catch XIDs that were materialised after this session's snapshot
			// was taken (M0100-0002).
			// A speculative row its inserter withdrew (xmax = xmin,
			// cancelSpeculativeRow) is dead to everybody: PG makes it
			// invisible (heap_abort_speculative). Waiting for its open inserter
			// made two sessions that had both withdrawn wait for each other.
			// M0149-0124.
			if xmin != storage.InvalidTransactionID && !own(xmin) && xmax != xmin && o.ctx.TxnMgr != nil && o.ctx.TxnMgr.IsXIDActive(xmin) {
				foundXID, o.awaited = xmin, storage.ItemPointer{Block: ptr.Block, Offset: at}
				case1 = true
				stop = true
				return false
			}
			// Case 2: visible-being-deleted. The tuple's xmin is already settled
			// from this snapshot's view (committed or our own xact), and xmax is
			// a non-lock-only in-flight non-self xact — i.e. someone is in the
			// middle of deleting (or cross-partition-moving) what would otherwise
			// be a real arbiter conflict. Upstream `_bt_check_unique` waits on
			// this xmax to determine whether the apparent conflict survives.
			// For an updater-bearing multixact (IS_MULTI set, LOCK_ONLY clear)
			// t_xmax is a MultiXactId — wait on its updater member, never on the
			// raw MultiXactId.
			if xmax != storage.InvalidTransactionID && !storage.IsHeapTupleLockOnly(tuple.Header.Infomask) {
				effXmax := xmax
				if storage.IsHeapTupleXmaxMulti(tuple.Header.Infomask) {
					effXmax = multixactUpdaterXID(o.ctx.MultiXact, xmax)
				}
				xminSettled := own(xmin) || (o.ctx.Snap.SeesCommittedXID(xmin))
				if effXmax != storage.InvalidTransactionID && !own(effXmax) &&
					xminSettled && o.ctx.TxnMgr != nil && o.ctx.TxnMgr.IsXIDActive(effXmax) {
					foundXID, o.awaited = effXmax, storage.ItemPointer{Block: ptr.Block, Offset: at}
					case1 = false
					stop = true
					return false
				}
			}
			// A row that is only locked is a conflict at once (HeapTupleSatisfiesDirty):
			// DO NOTHING does not wait, and DO UPDATE locks the row afterwards.
			return true // settled member — try the HOT successor
		})
		slot.RUnlock()
		o.ctx.Pool.Unpin(slot)
		return !stop, nil
	})
	return foundXID, case1, foundXID != 0
}

// applyInsert is the no-conflict happy path. Writes the heap row and
// updates ALL unique/PK indexes on tbl so subsequent probes via any
// unique index (not just the arbiter) can detect the inserted row.
// This is required when a table has multiple unique indexes and a future
// ON CONFLICT clause targets a non-arbiter index (e.g. after an earlier
// upsert conflict updated a column covered by a second unique index).
//
// Phase B semantics: if an expression-based arbiter is configured,
// encodeArbiterKey is called BEFORE the heap write (evaluating the arbiter
// expression, which may block on advisory locks in tests like
// insert-conflict-specconflict.spec). The resulting key is used for the
// arbiter btree entry so the expression is not re-evaluated during
// maintainUniqueIndexesForInsert.
func (o *upsertOp) applyInsert(rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, insertedLeaf Row, insertedParent Row) (storage.ItemPointer, *upsertConflict, error) {
	none := storage.ItemPointer{}
	// Phase B first call: evaluate arbiter expression BEFORE writing the heap row.
	// In PG, _bt_check_unique re-evaluates the index expression when building the
	// speculative btree key. Side-effectful expressions (blurt_and_lock_*) block
	// here until the controller releases the Phase-B advisory lock.
	var phaseBKey []byte
	var phaseBValues []Datum // of the arbiter's expressions
	raced := false
	if o.plan.OnConflict != nil && o.plan.OnConflict.ArbiterIndex != nil {
		key, err := o.ctx.arbiterKey(o.plan.OnConflict, o.plan.Table, insertedParent, none, o.plan.Pos(), o.ctx.arbiterKeepsNulls(o.plan.OnConflict), &phaseBValues)
		if err != nil {
			return none, nil, err
		}
		phaseBKey = key
	}
	// The other unique indexes: a duplicate there is an error, or skips the row
	// when the statement names no conflict target (ExecCheckIndexConstraints).
	// M0149-0124.
	bare := o.plan.OnConflict != nil && o.plan.OnConflict.AllArbiters
	except := o.arbiterIndexOIDOn(tbl)
	if phaseBKey == nil {
		// Nothing was probed: a NULL key, which conflicts only under NULLS NOT
		// DISTINCT.
		except = 0
	}
	excl := o.plan.OnConflict.ExclusionArbiter
	if excl != nil && o.plan.Table != nil && tbl.OID != o.plan.Table.OID {
		excl = o.resolveLeafArbiter(tbl, excl)
	}
	skipsRow := func(err error) bool {
		var ee *ExecError
		return isUniqueViolation(err) && (bare || excl != nil && errors.As(err, &ee) && ee.Constraint == excl.Name)
	}
	if excl != nil {
		// Before the other indexes: a conflict with the arbiter skips the row
		// whatever else it violates.
		ok, err := partialIndexAdmits(o.ctx, excl, tbl, cols, insertedLeaf)
		if ok && err == nil {
			err = checkUniqueIndex(o.ctx, tbl, excl, cols, insertedLeaf, rel, o.plan.Pos())
		}
		if skipsRow(err) {
			return none, &upsertConflict{otherIndex: true}, nil
		}
		if err != nil {
			return none, nil, err
		}
	}
	if uerr := checkUniqueIndexesForInsertExcept(o.ctx, tbl, cols, insertedLeaf, o.plan.Pos(), except); uerr != nil {
		if skipsRow(uerr) {
			return none, &upsertConflict{otherIndex: true}, nil
		}
		return none, nil, uerr
	}
	ptr, err := writeHeapRowReturning(o.ctx, rel, cols, insertedLeaf)
	if err != nil {
		return none, nil, err
	}
	o.retTID, o.hasRetTID = ptr, true
	// Insert the arbiter btree entry using the pre-computed Phase B key so the
	// expression is not re-evaluated (avoiding extra NOTICEs for plain INSERT).
	if phaseBKey != nil {
		// The Phase-B key is a PROBE key: it was built before the heap write, so
		// it cannot carry the TID the row now lives at. Under the blob format
		// that is exactly the entry key too (no TID in the bytes), and reusing it
		// is the point — it is what keeps a side-effectful arbiter expression
		// from being evaluated a second time. Under the tuple format the entry
		// key embeds the heap TID, so it has to be rebuilt now that there is one,
		// of the values that the expressions had.
		// M0130-S11.4 slice 3b-2c-ii-B2-c-vii.
		entryKey := phaseBKey
		if o.ctx.pgIndexKeyDesc(o.plan.OnConflict.ArbiterIndex) != nil {
			k, err := o.ctx.arbiterKey(o.plan.OnConflict, o.plan.Table, insertedParent, ptr, o.plan.Pos(), catalog.NullKeyedIndexEntries(), &phaseBValues)
			if err != nil {
				return none, nil, err
			}
			entryKey = k
		}
		if raced, err = o.insertArbiterEntry(entryKey, ptr); err != nil {
			return none, nil, err
		}
		// Register the speculative insertion token now that the unique index
		// entry is visible. SettleSpec is called by the caller after
		// probeSpeculativeConflict returns. M0100-0006b.
		if xid := o.ctx.Tx.XID; xid != storage.InvalidTransactionID {
			globalSpecReg.RegisterSpec(xid, o.ctx.backendPID())
		}
	} else if o.plan.OnConflict != nil && o.plan.OnConflict.ArbiterIndex != nil &&
		catalog.NullKeyedIndexEntries() && o.ctx.pgIndexKeyDesc(o.plan.OnConflict.ArbiterIndex) != nil {
		// No Phase-B key: a NULL conflict-key column, which never conflicts,
		// so there was nothing to probe. The row still gets its arbiter entry
		// in a cluster with null_keyed_index_entries, as PG files every heap
		// row in every index (the maintenance below skips the arbiter).
		k, err := o.ctx.arbiterKey(o.plan.OnConflict, o.plan.Table, insertedParent, ptr, o.plan.Pos(), catalog.NullKeyedIndexEntries(), &phaseBValues)
		if err != nil {
			return none, nil, err
		}
		o.updateProbe = takeUniqueProbe(o.ctx, insertedLeaf, o.arbiterIndexOn(tbl))
		err = o.maintainArbiter(k, ptr)
		o.updateProbe = nil
		if err != nil {
			return none, nil, err
		}
	}
	// Maintain all non-arbiter indexes. The arbiter was already handled above;
	// skipping it here prevents double-insertion and expression re-evaluation.
	// Capture each index's key so the DO UPDATE retry can reuse it without
	// re-evaluating a side-effectful expression index. M0100-0006b.
	specKeys, err := o.maintainNonArbiterIndexesCapture(tbl, cols, insertedLeaf, ptr, o.arbiterIndexOIDOn(tbl))
	if skipsRow(err) {
		return ptr, &upsertConflict{otherIndex: true}, nil
	}
	if err != nil {
		return none, nil, err
	}
	if raced {
		cptr, crow, found, err := o.probeSpeculativeConflict(rel, cols, phaseBKey, o.ctx.Tx.XID)
		if err != nil {
			return none, nil, err
		}
		if found {
			o.specIndexKeys, o.specInsertedLeaf = specKeys, insertedLeaf
			return ptr, &upsertConflict{ptr: cptr, row: crow}, nil
		}
	}
	o.specIndexKeys = specKeys
	o.specInsertedLeaf = insertedLeaf
	return ptr, nil, nil
}

// checkSecondTime is ExecOnConflictUpdate for a row that this command has
// inserted or updated itself: TM_Invisible.
func (o *upsertOp) checkSecondTime(rel storage.RelFileNode, ptr storage.ItemPointer) error {
	s, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
	if err != nil {
		return err
	}
	s.RLock()
	tup, gerr := storage.PageGetHeapTuple(s.Page(), ptr.Offset)
	s.RUnlock()
	o.ctx.Pool.Unpin(s)
	if gerr != nil {
		return nil // vacuumed: applyUpdate finds out
	}
	if st, _ := o.ctx.heapTupleUpdateStatus(&tup.Header, ptr); st != tmInvisible || !o.ctx.isOwnXID(tup.Header.Xmin) {
		return nil
	}
	return &ExecError{
		Code:    "21000",
		Message: "ON CONFLICT DO UPDATE command cannot affect row a second time",
		Hint:    "Ensure that no rows proposed for insertion within the same command have duplicate constrained values.",
	}
}

func (o *upsertOp) member(tbl *catalog.Table, rel storage.RelFileNode) *dmlMember {
	if o.members == nil {
		o.members = map[uint32]*dmlMember{}
	}
	m := o.members[tbl.OID]
	if m == nil {
		m = &dmlMember{tbl: tbl, rel: rel, cols: tbl.Columns}
		o.members[tbl.OID] = m
	}
	return m
}

func (o *upsertOp) conflictTarget(rel storage.RelFileNode, cols []catalog.Column, ptr storage.ItemPointer) *rowTarget {
	t := &rowTarget{ctx: o.ctx, rel: rel, cols: cols, ptr: ptr, req: multixact.StatusNoKeyUpdate, locks: true}
	if o.onConflictUpdateTouchesKeyColumn() {
		t.req = multixact.StatusUpdate
	}
	return t
}

// applyUpdate stamps xmax on the conflicting tuple and writes the
// updated row as a fresh heap tuple. ALL unique/PK indexes on tbl are
// updated so subsequent probes via any unique index can detect the row.
// The old index entries are left in place — visibility filtering at the
// next probe skips them because the old tuple's xmax is now stamped.
//
// updatedLeaf is the row in the leaf/target table's physical column order
// (used for the heap write). arbiterRow is in parent column order (used for
// arbiter key encoding). When they are the same — no partition column
// remapping needed — pass the same slice for both. M0097-0028.
//
// oldRow is the conflicting row's current version. The unique check of the
// new version runs after that version is stamped deleted, as ExecUpdate's
// ExecInsertIndexTuples runs after heap_update: _bt_check_unique then sees
// the old version as deleted by this transaction, never as a duplicate of
// the row that replaces it. Checking first made an expression arbiter whose
// key value is unchanged (lower('FooFoo') = lower('FOOFOO')) collide with
// itself once expression keys became probeable (M0148-0001c3a8;
// AI-20261210-000429-001, insert-conflict-do-update-2).
func (o *upsertOp) applyUpdate(rel storage.RelFileNode, tbl *catalog.Table, cols []catalog.Column, oldPtr storage.ItemPointer, oldRow Row, updatedLeaf Row, updatedParent Row) error {
	// Honour a row lock propagated forward onto this live version before
	// writing (M0118-0003 write-path wait, wired here for ON CONFLICT DO
	// UPDATE sibling-path parity — M0119-0009; applyUpdate previously
	// dropped a still-active conflicting locker via the plain stamp
	// instead of waiting for it, unlike the plain UPDATE path). reqStatus
	// mirrors the exact boolean the stamp call below already uses.
	reqStatus := multixact.StatusNoKeyUpdate
	if o.onConflictUpdateTouchesKeyColumn() {
		reqStatus = multixact.StatusUpdate
	}
	if err := waitForConflictingRowLock(o.ctx, rel, oldPtr.Block, oldPtr.Offset, reqStatus); err != nil {
		return err
	}
	// Materialise the XID BEFORE stamping xmax so the old tuple gets a
	// real delete stamp (not InvalidTransactionID). Without this, the old
	// tuple's xmax=0 would make it appear still-live to subsequent scans.
	if err := o.ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	pinned, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: oldPtr.Block})
	if err != nil {
		return err
	}
	pinned.Lock()
	// Preserve a pre-existing non-conflicting foreign locker into a {updater +
	// survivors} multi (M0118-0004 producer); plain single-xid stamp otherwise.
	// keysUpdated tracks whether the ON CONFLICT DO UPDATE SET list assigns a key
	// column (StatusUpdate vs StatusNoKeyUpdate).
	var upErr error
	var oldImage []byte
	var replaced []varatt.Pointer
	if oldHdrTup, herr := storage.PageGetHeapTuple(pinned.Page(), oldPtr.Offset); herr == nil {
		// heap_lock_tuple's TM_Updated / TM_Deleted: stamping the old version a
		// second time would leave two live versions of the row. M0149-0124.
		st, f := o.ctx.heapTupleUpdateStatus(&oldHdrTup.Header, oldPtr)
		if st != tmOK {
			pinned.Unlock()
			o.ctx.Pool.Unpin(pinned)
			if st == tmSelfModified || st == tmInvisible {
				if _, err := o.conflictTarget(rel, cols, oldPtr).found(st, f, "updated"); err != nil {
					return err
				}
				return errConflictRowDone
			}
			return errConflictRowChanged
		}
		if oldImage, upErr = loggedOldTuple(o.ctx, rel, cols, oldHdrTup); upErr == nil {
			replaced, upErr = externalValues(o.ctx, cols, &oldHdrTup)
		}
		if upErr == nil {
			upErr = stampUpdaterXmaxNonHOT(o.ctx, pinned.Page(), oldPtr.Offset, oldHdrTup.Header, o.onConflictUpdateTouchesKeyColumn())
		}
	} else {
		upErr = storage.PageSetHeapTupleXmax(pinned.Page(), oldPtr.Offset, effectiveWriterXID(o.ctx))
	}
	if err := upErr; err != nil {
		pinned.Unlock()
		o.ctx.Pool.Unpin(pinned)
		return err
	}
	if o.onConflictUpdateTouchesKeyColumn() {
		// ON CONFLICT DO UPDATE whose SET list assigns a key column locks the
		// conflicting tuple FOR UPDATE (LockTupleExclusive), reserving the key
		// via HEAP_KEYS_UPDATED so a concurrent FOR KEY SHARE waits until this
		// transaction commits — even when the key VALUE is unchanged (SET key=1).
		// Mirrors PG's ExecUpdateLockMode, which keys off ExecGetAllUpdatedCols
		// (the SET-list columns), not value comparison. M0118-0003
		// (tuplelock-partition).
		_ = storage.PageSetHeapTupleKeysUpdated(pinned.Page(), oldPtr.Offset)
	}
	derr := markHeapDeleteDirtyAndClearVM(o.ctx, pinned, rel, oldPtr.Block, oldPtr.Offset, effectiveWriterXID(o.ctx), oldImage)
	pinned.Unlock()
	o.ctx.Pool.Unpin(pinned)
	if derr != nil {
		return derr
	}
	// NOT NULL / CHECK / domain constraint enforcement on the finalized
	// updated row, mirroring the plain-UPDATE write paths (M0122-0005
	// follow-up — the DO UPDATE arm of ON CONFLICT previously enforced none
	// of these).
	if cerr := checkRowConstraintsForWrite(o.ctx, o.plan.Table, tbl, cols, updatedLeaf, uncheckedColumns(o.plan.Table.Columns, o.plan.OnConflict.Uncertain, nil)); cerr != nil {
		return cerr
	}
	// Unique indexes whose key changed (the arbiter included) are probed
	// for the new version; unchanged ones are skipped.
	if uerr := checkUniqueIndexesForUpdate(o.ctx, tbl, cols, oldRow, updatedLeaf, false, o.plan.Pos()); uerr != nil {
		return uerr
	}
	kept, err := keepToasted(o.ctx, tbl, cols, oldRow, updatedLeaf)
	if err != nil {
		return err
	}
	tup, err := prepareHeapTuple(o.ctx, rel, cols, kept)
	if err != nil {
		return err
	}
	newPtr, err := placeHeapTuple(o.ctx, rel, tup)
	if err != nil {
		return err
	}
	if err := toastDeleteReplaced(o.ctx, rel, cols, replaced, &tup); err != nil {
		return err
	}
	o.retTID, o.hasRetTID = newPtr, true
	if err := o.lockNewVersion(rel, newPtr); err != nil {
		return err
	}
	// Link the old tuple to the new version via t_ctid so a concurrent locker
	// (e.g. FOR KEY SHARE on a key-UPDATE conflict) that waits on the old
	// tuple's xmax can follow the ctid chain to the live successor instead of
	// reading a stale/self-pointing ctid. ON CONFLICT DO UPDATE never moves
	// partitions, so old and new always share rel. Mirrors the regular UPDATE
	// path's stampOldCtid. M0118-0003 (tuplelock-partition).
	if cerr := stampOldCtid(o.ctx, rel, oldPtr.Block, oldPtr.Offset, newPtr); cerr != nil {
		return cerr
	}
	// For expression-based arbiters, re-evaluate the arbiter expression for the
	// updated row (corresponds to PG's btree insert in ExecInsertIndexTuples).
	// This produces 2 NOTICEs for blurt_and_lock_* expression indexes, mirroring
	// PG's ExecOnConflictUpdate → ExecUpdate → ExecInsertIndexTuples behavior.
	if o.plan.OnConflict != nil && o.plan.OnConflict.ArbiterIndex != nil {
		key, err := o.ctx.arbiterEntryKey(o.plan.OnConflict, o.plan.Table, updatedParent, newPtr, o.plan.Pos())
		if err != nil {
			return err
		}
		if idx := o.arbiterIndexOn(tbl); idx != nil {
			o.updateProbe = takeUniqueProbe(o.ctx, updatedLeaf, idx)
		}
		err = o.maintainArbiter(key, newPtr)
		o.updateProbe = nil
		if err != nil {
			return err
		}
		if err := o.maintainNonArbiterIndexesForUpdate(tbl, cols, updatedLeaf, newPtr, o.arbiterIndexOIDOn(tbl)); err != nil {
			return err
		}
	} else {
		// No explicit arbiter: maintain all indexes, reusing speculative keys
		// where the indexed columns are unchanged. M0097-0028 / M0100-0006b.
		if err := o.maintainNonArbiterIndexesForUpdate(tbl, cols, updatedLeaf, newPtr, 0); err != nil {
			return err
		}
	}
	return nil
}

// lockNewVersion gives the new version of a conflicting row the lock of this
// transaction: heap_update carries on the one that ExecOnConflictLockRow took.
// `RETURNING xmax = 0` tells an inserted row from an updated one by it.
func (o *upsertOp) lockNewVersion(rel storage.RelFileNode, ptr storage.ItemPointer) error {
	buf, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
	if err != nil {
		return err
	}
	defer o.ctx.Pool.Unpin(buf)
	buf.Lock()
	defer buf.Unlock()
	t, err := storage.PageGetHeapTupleNoCopy(buf.Page(), ptr.Offset)
	if err != nil || t.Header.Xmax != storage.InvalidTransactionID {
		return err // other lockers are there, with this one
	}
	if err := storage.PageSetHeapTupleLockOnly(buf.Page(), ptr.Offset, effectiveWriterXID(o.ctx), storage.HeapXmaxKeyShrLock); err != nil {
		return err
	}
	o.ctx.Pool.MarkDirtyHint(buf) // a lock has no meaning after a crash
	return nil
}

// onConflictUpdateTouchesKeyColumn reports whether the ON CONFLICT DO UPDATE
// SET list assigns any column that participates in a unique/primary-key index
// of the target table. PG's ExecUpdateLockMode locks the conflicting tuple
// with LockTupleExclusive (key-reserving, HEAP_KEYS_UPDATED) whenever the set
// of updated columns overlaps INDEX_ATTR_BITMAP_KEY — regardless of whether the
// new key value differs from the old. A no-key UPDATE (SET on non-key columns)
// stays LockTupleNoKeyExclusive and does NOT conflict with a concurrent
// FOR KEY SHARE. M0118-0003 (tuplelock-partition).
func (o *upsertOp) onConflictUpdateTouchesKeyColumn() bool {
	oc := o.plan.OnConflict
	if oc == nil || oc.Action != optimizer.OnConflictActionUpdate || len(oc.UpdateSet) == 0 {
		return false
	}
	tbl := o.plan.Table
	if tbl == nil || o.ctx.Catalog == nil {
		return false
	}
	setCols := make(map[string]struct{})
	for i, expr := range oc.UpdateSet {
		if expr == nil || i >= len(tbl.Columns) {
			continue
		}
		setCols[tbl.Columns[i].Name] = struct{}{}
	}
	if len(setCols) == 0 {
		return false
	}
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if !isKeyIndex(idx) {
			continue
		}
		for _, col := range idx.Columns {
			if _, ok := setCols[col]; ok {
				return true
			}
		}
	}
	return false
}

// maintainArbiter inserts a precomputed (conflict-key → ptr) entry into the
// arbiter index. A nil key means no entry: a NULL conflict-key column in the
// blob format or in a cluster without null_keyed_index_entries (with the
// capability the entry key carries the NULLs and is filed).
func (o *upsertOp) maintainArbiter(key []byte, ptr storage.ItemPointer) error {
	if o.arbiterTree == nil {
		return nil
	}
	if key == nil {
		return nil
	}
	idx := o.arbiterIndexOn(o.writeTbl)
	if idx == nil {
		return o.insertArbiterKey(key, ptr)
	}
	// The new version of an updated row carries a changed arbiter key only after
	// checkUniqueIndexesForUpdate passed it, which left a probe for it.
	return insertUnique(uniqueStripeOf(o.ctx, idx, o.writeTbl.Columns, key), o.updateProbe, func() error { return o.insertArbiterKey(key, ptr) })
}

func (o *upsertOp) insertArbiterKey(key []byte, ptr storage.ItemPointer) error {
	if o.arbiterTree == nil || key == nil {
		return nil
	}
	return indexInsertError(o.arbiterTree.Insert(key, ptr), o.plan.OnConflict.ArbiterIndex, ptr)
}

// maintainNonArbiterIndexesCapture inserts a (key → ptr) entry into every
// non-arbiter index on tbl and returns the per-index key bytes it computed,
// keyed by index OID. skipOID is the arbiter index (handled separately by the
// caller); pass 0 to maintain all indexes. The captured keys let the ON
// CONFLICT DO UPDATE retry reuse a side-effectful expression index's key
// without re-evaluating it. Mirrors maintainUniqueIndexesForInsertSkipArbiter
// but records what it wrote. M0100-0006b.
func (o *upsertOp) maintainNonArbiterIndexesCapture(tbl *catalog.Table, cols []catalog.Column, row Row, ptr storage.ItemPointer, skipOID uint32) (map[uint32][]byte, error) {
	if o.ctx.Catalog == nil || o.ctx.Pool == nil {
		return nil, nil
	}
	captured := make(map[uint32][]byte)
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if skipOID != 0 && idx.OID == skipOID {
			continue
		}
		// A partial index files only the rows its predicate admits
		// (ExecInsertIndexTuples, M0148-0001c3).
		if ok, err := partialIndexAdmits(o.ctx, idx, tbl, cols, row); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		key, err := insertIndexEntry(o.ctx, idx, tbl, cols, row, ptr)
		if err != nil {
			return nil, err
		}
		if key != nil {
			captured[idx.OID] = key
		}
	}
	return captured, nil
}

// maintainNonArbiterIndexesForUpdate inserts (key → ptr) entries for the
// updated row into every non-arbiter index. When an index's key value is
// provably unchanged from the speculatively-inserted row (cached in
// o.specIndexKeys), the cached key is reused so a side-effectful expression
// index (e.g. blurt_and_lock_*) is not re-evaluated — mirroring PG's HOT
// update, which touches no index when no indexed column changed. Indexes whose
// referenced columns changed, whose expression we cannot statically analyse, or
// that were never speculatively inserted are evaluated normally. M0100-0006b.
func (o *upsertOp) maintainNonArbiterIndexesForUpdate(tbl *catalog.Table, cols []catalog.Column, row Row, ptr storage.ItemPointer, skipOID uint32) error {
	if o.ctx.Catalog == nil || o.ctx.Pool == nil {
		return nil
	}
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if skipOID != 0 && idx.OID == skipOID {
			continue
		}
		// A partial index files only the rows its predicate admits
		// (ExecInsertIndexTuples, M0148-0001c3).
		if ok, err := partialIndexAdmits(o.ctx, idx, tbl, cols, row); err != nil {
			return err
		} else if !ok {
			continue
		}
		// The cache exists to avoid RE-EVALUATING a side-effectful expression
		// index. A key in the tuple format has the heap TID of the row that it
		// was built for.
		if cached, ok := o.specIndexKeys[idx.OID]; ok && indexHasExprKey(idx) && o.indexKeyUnchangedFromSpec(idx, cols, row) {
			if o.ctx.pgIndexKeyDesc(idx) != nil {
				cached = slices.Clone(cached)
				nbtree.SetPGIndexTupleTID(cached, ptr)
			}
			tree, err := openIndexForInsert(o.ctx, idx, ptr)
			if err != nil {
				return err
			}
			if tree == nil {
				continue
			}
			if err := indexInsertError(insertUniqueEntry(o.ctx, idx, cols, nil, tree, cached, ptr), idx, ptr); err != nil {
				return err
			}
			continue
		}
		if _, err := insertIndexEntry(o.ctx, idx, tbl, cols, row, ptr); err != nil {
			return err
		}
	}
	return nil
}

// indexKeyUnchangedFromSpec reports whether idx's key value is provably the same
// for the updated row as for the speculatively-inserted row (o.specInsertedLeaf).
// It is true only when every base column the index references holds an equal
// Datum in both rows. It returns false conservatively when the speculative row
// is absent, a referenced column cannot be resolved, or an expression contains
// an AST node collectExprColumnNames does not understand — in which case the
// caller re-evaluates the index expression. M0100-0006b.
func (o *upsertOp) indexKeyUnchangedFromSpec(idx *catalog.Index, cols []catalog.Column, row Row) bool {
	return o.specInsertedLeaf != nil && indexColumnsEqual(idx, cols, row, o.specInsertedLeaf)
}

// indexColumnsEqual reports that a and b have the same values in all columns
// that the keys of idx are computed from. It evaluates no expression.
func indexColumnsEqual(idx *catalog.Index, cols []catalog.Column, a, b Row) bool {
	refs := make(map[string]struct{})
	for i, colName := range idx.Columns {
		if colName != "" {
			refs[colName] = struct{}{}
			continue
		}
		if i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
			return false
		}
		if !collectExprColumnNames(*idx.ColExprs[i], refs) {
			return false
		}
	}
	for name := range refs {
		ord := -1
		for j := range cols {
			if cols[j].Name == name {
				ord = j
				break
			}
		}
		if ord < 0 || ord >= len(a) || ord >= len(b) {
			return false
		}
		if !datumEquals(a[ord], b[ord]) {
			return false
		}
	}
	return true
}

// collectExprColumnNames walks an index-expression AST and records every
// base-column name it references (lower-cased) into out. It returns false if it
// meets a node type it does not understand — a subquery, parameter, or any
// shape that could hide a column dependency — so the caller conservatively
// assumes the expression may depend on a changed column. Only the node shapes
// that can legally appear in an index expression are handled. M0100-0006b.
func collectExprColumnNames(e parser.Expr, out map[string]struct{}) bool {
	switch n := e.(type) {
	case nil:
		return true
	case *parser.ColumnRef:
		out[n.Column] = struct{}{}
		return true
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.NullConst, *parser.BooleanConst, *parser.TypedStringLit,
		*parser.IntervalLit, *parser.DefaultMarker, *parser.ParamRef:
		return true
	case *parser.FuncCall:
		for i := range n.Args {
			if !collectExprColumnNames(n.Args[i], out) {
				return false
			}
		}
		return true
	case *parser.BinaryOp:
		return collectExprColumnNames(n.Left, out) && collectExprColumnNames(n.Right, out)
	case *parser.UnaryOp:
		return collectExprColumnNames(n.Operand, out)
	case *parser.CastExpr:
		return collectExprColumnNames(n.Operand, out)
	case *parser.CollateExpr:
		return collectExprColumnNames(n.Operand, out)
	case *parser.CaseExpr:
		if !collectExprColumnNames(n.Operand, out) || !collectExprColumnNames(n.Else, out) {
			return false
		}
		for _, w := range n.Whens {
			if !collectExprColumnNames(w.When, out) || !collectExprColumnNames(w.Then, out) {
				return false
			}
		}
		return true
	case *parser.RowExpr:
		for i := range n.Elems {
			if !collectExprColumnNames(n.Elems[i], out) {
				return false
			}
		}
		return true
	case *parser.ArrayConstructorExpr:
		for i := range n.Elements {
			if !collectExprColumnNames(n.Elements[i], out) {
				return false
			}
		}
		return true
	case *parser.ArraySubscriptExpr:
		return collectExprColumnNames(n.Base, out) && collectExprColumnNames(n.Index, out) && collectExprColumnNames(n.Upper, out)
	case *parser.IsNullExpr:
		return collectExprColumnNames(n.Operand, out)
	default:
		return false
	}
}

// probeSpeculativeConflict scans the arbiter btree for a live row that is NOT
// owned by the current transaction. Called after applyInsert to detect concurrent
// commits that happened during Phase B's blocking window. Returns (ptr, row, true)
// if a conflict is found; (zero, nil, false) otherwise.
func (o *upsertOp) probeSpeculativeConflict(rel storage.RelFileNode, cols []catalog.Column, key []byte, selfXID storage.TransactionID) (storage.ItemPointer, Row, bool, error) {
	if o.arbiterTree == nil || key == nil {
		return storage.ItemPointer{}, nil, false, nil
	}
	var (
		foundPtr storage.ItemPointer
		foundRow Row
		found    bool
	)
	scanErr := o.arbiterTree.RangeScan(key, key, func(_ []byte, ptr storage.ItemPointer) (bool, error) {
		slot, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
		if err != nil {
			return false, err
		}
		slot.RLock()
		// The index entry references the update-chain ROOT — a committed
		// HOT update leaves the live version deeper in the chain, so the
		// self/liveness checks run per member (M0143-0010).
		stop := false
		var memberErr error
		eachHeapChainMember(slot.Page(), ptr.Offset, func(tuple storage.HeapTuple, mslot uint16) bool {
			// Skip our own speculatively-inserted row.
			if selfXID != storage.InvalidTransactionID && tuple.Header.Xmin == selfXID {
				return true
			}
			if !tupleHoldsUniqueKey(o.ctx, tuple.Header) {
				return true // dead member — try the HOT successor
			}
			row, derr := o.ctx.decodeHeapTuple(cols, tuple)
			if derr != nil {
				memberErr = derr
				stop = true
				return false
			}
			foundPtr = storage.ItemPointer{Block: ptr.Block, Offset: mslot}
			foundRow = row
			found = true
			stop = true
			return false
		})
		slot.RUnlock()
		o.ctx.Pool.Unpin(slot)
		if memberErr != nil {
			return false, memberErr
		}
		return !stop, nil
	})
	if scanErr != nil {
		return storage.ItemPointer{}, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: scanErr.Error()}
	}
	return foundPtr, foundRow, found, nil
}

// cancelSpeculativeRow stamps xmax=selfXID on a speculatively-inserted heap row,
// making it dead to subsequent scans. Called when a post-insert speculative conflict
// is detected and the new row must be discarded in favour of DO UPDATE / DO NOTHING.
func (o *upsertOp) cancelSpeculativeRow(rel storage.RelFileNode, cols []catalog.Column, ptr storage.ItemPointer) error {
	if err := o.ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	pinned, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
	if err != nil {
		return err
	}
	pinned.Lock()
	// Preserve a pre-existing non-conflicting foreign locker (M0118-0004
	// producer). This is a DELETE (StatusUpdate, keysUpdated=true) → no-op unless
	// a non-conflicting locker survives; wired for sibling-path parity.
	var serr error
	var external []varatt.Pointer
	if oldHdrTup, herr := storage.PageGetHeapTuple(pinned.Page(), ptr.Offset); herr == nil {
		if external, err = externalValues(o.ctx, cols, &oldHdrTup); err != nil {
			pinned.Unlock()
			o.ctx.Pool.Unpin(pinned)
			return err
		}
		serr = stampUpdaterXmaxNonHOT(o.ctx, pinned.Page(), ptr.Offset, oldHdrTup.Header, true)
	} else {
		serr = storage.PageSetHeapTupleXmax(pinned.Page(), ptr.Offset, effectiveWriterXID(o.ctx))
	}
	var derr error
	if serr == nil {
		derr = markHeapDeleteDirtyAndClearVM(o.ctx, pinned, rel, ptr.Block, ptr.Offset, effectiveWriterXID(o.ctx), nil)
	}
	pinned.Unlock()
	o.ctx.Pool.Unpin(pinned)
	if serr != nil {
		return serr
	}
	if derr != nil {
		return derr
	}
	return toastDeleteReplaced(o.ctx, rel, cols, external, nil)
}

func (o *upsertOp) maintainArbiterRow(row Row, ptr storage.ItemPointer) error {
	key, err := o.ctx.arbiterEntryKey(o.plan.OnConflict, o.plan.Table, row, ptr, o.plan.Pos())
	if err != nil {
		return err
	}
	return o.maintainArbiter(key, ptr)
}

// evalUpdate builds the merged 2N-wide row (existing || inserted)
// and evaluates UpdateWhere + UpdateSet against it. Returns
// (updatedRow, false, nil) when the update should apply,
// (_, true, nil) when UpdateWhere evaluates false (skip silently
// per upstream — no DO NOTHING fallback).
func (o *upsertOp) evalUpdate(existing, inserted Row, at storage.ItemPointer) (Row, bool, error) {
	merged := make(Row, 0, len(existing)+len(inserted))
	merged = append(merged, existing...)
	merged = append(merged, inserted...)
	slot := returningSlot(merged, at, true)
	if pred := o.plan.OnConflict.UpdateWhere; pred != nil {
		v, err := evalQual(pred, slot, o.ctx)
		if err != nil {
			return nil, false, err
		}
		if v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
			return nil, true, nil
		}
	}
	// Clear multi-column subquery cache so each conflict row gets a fresh evaluation.
	clear(o.ctx.MultiAssignSubqCache)
	updated := make(Row, len(existing))
	for i := range existing {
		expr := o.plan.OnConflict.UpdateSet[i]
		if expr == nil {
			updated[i] = existing[i]
			continue
		}
		v, err := evalExprSlot(expr, slot, o.ctx)
		if err != nil {
			return nil, false, err
		}
		updated[i] = v
	}
	return updated, false, nil
}

// encodeArbiterKey turns the inserted row's conflict-key columns
// into the byte form the arbiter btree stores. Returns (nil, nil)
// when any conflict-key column is NULL — signals "no probe, no
// maintenance" to the caller (matches upstream's NULL-never-
// matches semantics for unique-constraint inference). Multi-column
// arbiters are supported by concatenating per-column encodings.
// For expression-based arbiter columns (ArbiterColumns[i] == -1),
// the expression in ArbiterExprs[i] is evaluated against row.
func encodeArbiterKey(ctx *Context, oc *optimizer.OnConflictPlan, tbl *catalog.Table, row Row, pos int) ([]byte, error) {
	if oc.ArbiterIndex == nil || len(oc.ArbiterColumns) == 0 {
		return nil, nil
	}
	var out []byte
	slot := rowSlotView(row)
	for i, ord := range oc.ArbiterColumns {
		var v Datum
		if ord == -1 {
			// Expression-based arbiter column — evaluate the expression.
			if len(oc.ArbiterExprs) <= i || oc.ArbiterExprs[i] == nil {
				// No expression available (e.g. after catalog restore). Skip.
				return nil, nil
			}
			var err error
			v, err = evalExprSlot(oc.ArbiterExprs[i], slot, ctx)
			if err != nil {
				return nil, err
			}
			if v.IsNull() {
				// NULL expression result never conflicts.
				return nil, nil
			}
			// Encode the expression result as a text/varchar key.
			k := encodeArbiterExprKey(ctx, v, oc.ArbiterExprs[i], pos)
			if k == nil {
				return nil, &ExecError{Code: "42804", Pos: pos, Message: "expression-based arbiter column produced unsupported datum type"}
			}
			out = append(out, k...)
			continue
		}
		v = row[ord]
		if v.IsNull() {
			// NULL never conflicts per upstream semantics.
			return nil, nil
		}
		col := &tbl.Columns[ord]
		k, ee := encodeBTreeKeyForColumn(ctx, v, col, pos)
		if ee != nil {
			return nil, ee
		}
		out = append(out, k...)
	}
	return out, nil
}

// encodeArbiterExprKey encodes a Datum produced by an expression key column
// into BTree key bytes. It is the expression-side sibling of
// encodeBTreeKeyForColumn and is shared by all three expression-key paths:
// ON CONFLICT arbiter probing (encodeArbiterKey), the runtime index-maintain
// path (encodeExprIndexKey in operators_storage.go) and the bulk build /
// REINDEX path (encodeCompositeBTreeKeyWithExprs in operators_ddl.go). Every
// arm must therefore stay byte-identical across those callers — a key written
// by one and re-derived by another has to land on the same bytes.
//
// Dispatch is on the runtime Datum kind rather than a declared column type,
// because an expression key column has no catalog column to consult
// (idx.Columns[i] == ""). Kind dispatch is sound as long as an expression
// yields a stable kind across rows, which holds for every builtin goopg
// evaluates today EXCEPT float4/float8 (see the deferral ledger row for the
// remaining mixed-kind cases).
//
// float is the exception, and the reason keyExpr exists. goopg has no
// KindFloat: the codec re-parses a stored float's PGFloatOut text
// (floatTextDatum), so one float column yields KindNumeric for 1.5 and
// KindString for 1e+30 / Infinity / NaN. Under pure kind dispatch those two
// rows would land in the SAME index under DIFFERENT encodings (EncodeNumericKey
// vs EncodeVarchar), which is not an ordering at all. So when the key
// expression's static result type (planner.ExprResultType) is a float type,
// every row goes through EncodeFloat8 — the same encoder a float8 *column* key
// uses, whose bit-flip order puts NaN last exactly as PG's float8 opclass does.
// keyExpr may be nil (callers that have no resolved expression); then the kind
// dispatch below applies unchanged.
//
// enum is the second type-directed arm, and the reason ctx exists. An enum
// *column* key is EncodeFloat8(enumsortorder) — the label's DECLARATION order,
// which is what PG's enum_ops orders by (enum_cmp → enumsortorder,
// src/backend/utils/adt/enum.c) — and every column path converts a KindString
// label to KindEnum first (M0097-0022) precisely so that holds. An expression
// key column has no catalog column, so that conversion never ran and a label
// reached the KindString arm below: the index came out in ALPHABETICAL label
// order ('happy' < 'ok' < 'sad') instead of enum order (sad < ok < happy). Two
// consequences, both real: an ordered read of the index disagrees with the
// type's ordering, and a row whose datum did arrive as KindEnum (the seq-scan
// path injects those) encoded 8 float bytes into the same index as the label
// bytes — the float bug's mixed-encoding shape again. So when the key
// expression's static result type names a user enum, the label is resolved
// through the catalog and every row goes through EncodeFloat8(sort order).
//
// Each arm reuses the same order-preserving encoder that the equivalent
// declared column type would use, so bytewise comparison of the encoded key
// reproduces the SQL ordering of the expression's result type:
//
//	KindString  → EncodeVarchar   (text/varchar/uuid/name)
//	KindInt     → EncodeInt8      (int2/int4/int8 widened to int64)
//	KindNumeric → EncodeNumericKey(mantissa, scale)
//	KindTime    → EncodeTimestamp (micros since the PG epoch; date/time
//	                               subtypes order correctly under the same
//	                               scale, so no subtype tag is needed)
//	KindBool    → EncodeInt8(0/1) (false < true, PG's boolean btree order)
//	KindEnum    → EncodeFloat8(sort order)  — same as the enum column path
//	KindBytes   → EncodeVarchar   (bytea; escaped encoding is bytewise-order
//	                               preserving and self-terminating)
//
// Returns nil for a kind with no btree encoding; callers treat that as
// "row not indexable" rather than an error.
func encodeArbiterExprKey(ctx *Context, v Datum, keyExpr optimizer.Expr, pos int) []byte {
	if exprKeyIsFloat(keyExpr) {
		f, _, ok := datumToFloat64ForKey(v)
		if !ok {
			return nil
		}
		return nbtree.EncodeFloat8(f)
	}
	if et, ok := exprKeyEnumType(ctx, keyExpr); ok {
		order, ok := enumSortOrderForKey(et, v)
		if !ok {
			// A value that is not a label of this enum cannot be placed in the
			// type's order; the row is simply not indexed, as for any other
			// kind the encoder has no arm for.
			return nil
		}
		return nbtree.EncodeFloat8(order)
	}
	switch v.Kind {
	case KindString:
		return nbtree.EncodeVarchar([]byte(v.StringValue()))
	case KindInt:
		return nbtree.EncodeInt8(v.Int)
	case KindNumeric:
		return nbtree.EncodeNumericKey(numericMant(v), v.Scale)
	case KindTime:
		return nbtree.EncodeTimestamp(v.Int)
	case KindBool:
		if v.BoolValue() {
			return nbtree.EncodeInt8(1)
		}
		return nbtree.EncodeInt8(0)
	case KindEnum:
		return nbtree.EncodeFloat8(v.EnumSortOrder())
	case KindBytes:
		return nbtree.EncodeVarchar(v.BytesValue())
	}
	return nil
}

// exprKeyIsFloat reports whether an index key expression's static result type is
// a float type, which is the one case where encodeArbiterExprKey cannot dispatch
// on the runtime Datum kind (see its comment). Resolution failure means "not
// known to be float" and leaves the kind dispatch in charge — the pre-M0119-0006
// behaviour — so an expression whose type goopg cannot resolve is never made
// worse by this check.
func exprKeyIsFloat(keyExpr optimizer.Expr) bool {
	if keyExpr == nil {
		return false
	}
	t, ok := optimizer.ExprResultType(keyExpr)
	return ok && !t.IsArray && isFloat8Type(t.Name)
}

// exprKeyEnumType reports the enum type an index key expression yields, when it
// yields one. Like exprKeyIsFloat, a resolution failure means "not known to be
// an enum" and leaves the runtime kind dispatch in charge, so nothing an earlier
// goopg indexed stops being indexed.
//
// planner.ExprResultType already returns a user enum's type NAME for the shapes
// an enum key expression actually takes (a ColumnRef of enum type, a CAST to the
// enum, a CASE over them); it is the catalog, not the planner, that decides
// whether that name is an enum. exactTypeOID deliberately refuses to resolve
// non-builtin type names, so a FuncCall *over* an enum argument still declines —
// conservative in the same direction.
func exprKeyEnumType(ctx *Context, keyExpr optimizer.Expr) (*catalog.EnumType, bool) {
	if ctx == nil || keyExpr == nil {
		return nil, false
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || im == nil {
		return nil, false
	}
	t, ok := optimizer.ExprResultType(keyExpr)
	if !ok || t.IsArray || t.Name == "" {
		return nil, false
	}
	et, isEnum := im.LookupEnum(t.Name)
	if !isEnum || et == nil {
		return nil, false
	}
	return et, true
}

// enumSortOrderForKey resolves the enumsortorder an enum-typed key datum encodes
// under. A datum that already went through a KindEnum injection carries the
// order; one that did not is still the raw label, and the catalog entry is what
// turns it into an order — the same label→order step every enum COLUMN path
// performs before calling encodeBTreeKeyForColumn (M0097-0022).
func enumSortOrderForKey(et *catalog.EnumType, v Datum) (float64, bool) {
	switch v.Kind {
	case KindEnum:
		return v.EnumSortOrder(), true
	case KindString:
		label := v.StringValue()
		for _, ev := range et.Values {
			if ev.Label == label {
				return ev.SortOrder, true
			}
		}
	}
	return 0, false
}

// exprKeyDecodeType is the DECODE-side twin of encodeArbiterExprKey: given the
// statically resolved SQL result type of an expression key column
// (planner.ExprResultType), it returns the *surrogate* column type whose
// decoder in decodeIndexKeyColumn consumes exactly the bytes the encoder above
// wrote, plus whether a user opclass comparator may be handed the decoded
// Datum.
//
// The surrogate is NOT always the SQL type, because encodeArbiterExprKey
// dispatches on the runtime Datum *kind*, not on a declared type — every
// integer width goes through EncodeInt8 (8 bytes) where an int4 *column* key
// would be 4, and every date/time value goes through EncodeTimestamp (micros)
// where a date *column* key would be int4 days. Decoding an expression key
// under its SQL type would therefore consume the wrong width and desynchronize
// the whole composite walk. Any change to an encodeArbiterExprKey arm must
// change the matching row here (Hard-won Rule #2: sibling paths move together;
// TestExprKeyDecodeTypeRoundTrip pins the pairing).
//
// allowRoutine is false where the surrogate's decoded Datum kind does not match
// what a comparator declared over the SQL type expects: a bool expression
// decodes as an integer 0/1 and a bytea expression as a string, so feeding
// either to a user FUNCTION 1 routine could invent an ordering. Those columns
// still decode (so the walk stays aligned) but keep the engine's byte order,
// which for both encodings is the type's own order anyway.
//
// ok=false means the expression's key bytes are not invertible at all — the
// caller must decline the whole index. That covers the kinds encodeArbiterExprKey
// has no arm for (float4/float8 — such a row is simply not indexed today) and
// enums, whose EncodeFloat8(sort order) key cannot be turned back into a label
// without the enum catalog entry.
func exprKeyDecodeType(t catalog.Type) (surrogate catalog.Type, allowRoutine bool, ok bool) {
	if t.IsArray {
		return catalog.Type{}, false, false
	}
	switch t.Name {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "oid":
		// KindInt → EncodeInt8, regardless of the declared width.
		return catalog.Type{Name: "int8"}, true, true
	case "bool", "boolean":
		// KindBool → EncodeInt8(0/1): decodes as an integer, not a boolean.
		return catalog.Type{Name: "int8"}, false, true
	case "numeric", "decimal":
		return catalog.Type{Name: "numeric"}, true, true
	case "date", "time", "time without time zone", "timestamp",
		"timestamp without time zone", "timestamptz", "timestamp with time zone":
		// KindTime → EncodeTimestamp (int64 micros) for every subtype.
		return catalog.Type{Name: "timestamp"}, true, true
	case "text", "varchar", "character varying", "char", "character", "bpchar",
		"name", "uuid":
		return catalog.Type{Name: "text"}, true, true
	case "bytea":
		// KindBytes → EncodeVarchar: same self-delimiting form as text, but the
		// decoded Datum is a string of raw bytes.
		return catalog.Type{Name: "text"}, false, true
	case "float4", "float8", "real", "double precision", "double", "float":
		// Type-directed arm (exprKeyIsFloat), not kind dispatch: every float key
		// is EncodeFloat8, exactly as a float8 COLUMN key is. allowRoutine is
		// true because the decode is the column path's decode too — a float8
		// column key also comes back as the 'g'-formatted string a comparator
		// declared over float8 already sees.
		return catalog.Type{Name: "float8"}, true, true
	}
	return catalog.Type{}, false, false
}
 
