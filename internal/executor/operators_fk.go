package executor

// M0097-0014: CHECK constraint enforcement added at the bottom of this file.

// operators_fk.go — FK referential integrity enforcement.
//
// The checks and actions themselves are in ri_event.go. Here are the scans they
// use, and the checks of DEFERRABLE INITIALLY DEFERRED constraints, which are
// queued in BasicSession.deferredFKChecks and run by execCommit.

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// fkXmaxIsKeyChanging reports whether a single-transaction (non-multi,
// non-lock-only) xmax stamped on a matched parent row represents a
// key-changing modification — a key-column UPDATE or a DELETE — which is the
// only kind of in-flight change that conflicts with FK enforcement's implicit
// FOR KEY SHARE lock.  A plain no-key UPDATE (HEAP_KEYS_UPDATED clear, with a
// successor t_ctid) leaves the referenced key intact and does NOT conflict, so
// the FK check must not wait on it (isolation spec fk-deadlock).
//
// goopg does not stamp HEAP_KEYS_UPDATED on DELETE the way upstream
// heap_delete does, so a delete is recognised structurally: its t_ctid points
// at the tuple itself (or is invalid) rather than at a successor version —
// the same test used by lockRowsOp.chainMembers (M0118-0003).
func fkXmaxIsKeyChanging(hdr storage.HeapTupleHeader, self storage.ItemPointer) bool {
	if hdr.Infomask2&storage.HeapKeysUpdated != 0 {
		return true
	}
	if hdr.CTID.Block == storage.InvalidBlockNumber ||
		(hdr.CTID.Block == self.Block && hdr.CTID.Offset == self.Offset) {
		return true
	}
	return false
}

// multixactUpdaterIsKeyChanging reports whether the updater member of an
// updater-bearing MultiXactId xmax performed a key-changing modification
// (StatusUpdate = key UPDATE or DELETE) as opposed to a no-key UPDATE
// (StatusNoKeyUpdate).  Only a key-changing updater conflicts with FK
// enforcement's FOR KEY SHARE lock.  Callers MUST have already established
// that the xmax is a non-lock-only multi with an updater member.
func multixactUpdaterIsKeyChanging(mxs *multixact.Store, xmax storage.TransactionID) bool {
	if mxs == nil {
		return false
	}
	members, ok := mxs.Members(multixact.MultiXactId(xmax))
	if !ok {
		return false
	}
	for _, m := range members {
		if m.Status.IsUpdate() {
			return m.Status == multixact.StatusUpdate
		}
	}
	return false
}

// fkCheckDeferred reports whether fk's enforcement should be queued to COMMIT
// instead of run immediately. It honours both the constraint's declared
// DEFERRABLE INITIALLY {DEFERRED|IMMEDIATE} mode and any in-effect
// SET CONSTRAINTS override on the session (0119-0004). Only a DEFERRABLE
// constraint inside an explicit transaction can ever be deferred. With no
// SET CONSTRAINTS in effect this reproduces the prior
// `fk.Deferrable && fk.InitiallyDeferred && InExplicitTransaction()` predicate
// exactly.
func fkCheckDeferred(ctx *Context, fk catalog.ForeignKey) bool {
	if !fk.Deferrable || ctx.Session == nil || !ctx.Session.InExplicitTransaction() {
		return false
	}
	if sess, ok := ctx.Session.(*BasicSession); ok {
		return sess.FKConstraintDeferred(fk.Name, fk.InitiallyDeferred)
	}
	return fk.InitiallyDeferred
}

// partitionParentTable returns the partitioned parent of child, preferring the
// Table.PartitionParentOID field (set on the CREATE TABLE … PARTITION OF path)
// and falling back to the live partitionChildren map (ATTACH PARTITION leaves
// the field 0). Returns nil when child is not a partition of anything.
func partitionParentTable(im *catalog.InMemory, child *catalog.Table) *catalog.Table {
	if im == nil || child == nil {
		return nil
	}
	poid := child.PartitionParentOID
	if poid == 0 {
		var ok bool
		poid, ok = im.PartitionParentOf(child.OID)
		if !ok {
			return nil
		}
	}
	parent, ok := im.LookupTableByOID(poid, catalog.NamespaceDBOid(child.DBOid))
	if !ok {
		return nil
	}
	return parent
}

// runAllDeferredFKChecks verifies every queued deferred FK constraint.
// Called by execCommit before TxnMgr.Commit. Returns a 23503 error if
// any constraint is violated.
// RunDeferredFKChecks runs every FK constraint check queued during the current
// transaction (DEFERRABLE constraints deferred by INITIALLY DEFERRED or by an
// in-effect SET CONSTRAINTS … DEFERRED) and clears the queue. The simple-query
// COMMIT path bypasses transactionOp.execCommit, so it must invoke this before
// TxnMgr.Commit; a violation returns a 23503 *ExecError so the caller can roll
// the transaction back. No-op when nothing is queued. 0119-0004 / M0096-0011.
func RunDeferredFKChecks(ctx *Context, sess *BasicSession) error {
	if sess == nil || ctx == nil || ctx.Pool == nil {
		return nil
	}
	checks := sess.TakeDeferredFKChecks()
	if len(checks) == 0 {
		return nil
	}
	return runAllDeferredFKChecks(ctx, checks)
}

func runAllDeferredFKChecks(ctx *Context, checks []DeferredFKCheck) error {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || len(checks) == 0 {
		return nil
	}
	snap, query := ctx.Snap, ctx.afterTrigQuery
	defer func() { ctx.Snap, ctx.afterTrigQuery = snap, query }()
	ctx.afterTrigQuery = &afterTriggerQuery{firing: true}
	if ctx.TxnMgr != nil {
		s, err := ctx.TxnMgr.SnapshotFor(ctx.Tx)
		if err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
		ctx.Snap = s.Clone()
	}
	// The tables may have been altered since.
	current := func(tbl *catalog.Table) (*catalog.Table, bool) {
		return im.LookupTableByOID(tbl.OID, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	type constraint struct {
		child uint32
		name  string
	}
	scanned := map[constraint]bool{}
	for i := range checks {
		c := &checks[i]
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if c.ref != nil {
			ref := *c.ref
			var child, parent, row bool
			ref.child, child = current(ref.child)
			ref.parent, parent = current(ref.parent)
			ref.row, row = current(ref.row)
			if !child || !parent || !row {
				continue
			}
			err := func() error {
				defer ctx.beginRIQuery(true)()
				return ref.assertUnreferenced(ctx, true)
			}()
			if err != nil {
				return err
			}
			continue
		}
		// Not c.row.owner: the constraint can be one of a partition of it.
		owner, ok := im.LookupTableByOID(c.ChildOID, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		if !ok {
			continue
		}
		stored, ok := current(c.row.stored)
		if !ok {
			continue
		}
		if ctx.Catalog.RelFileNode(stored) != c.rel {
			// PostgreSQL does not let the table be rewritten or truncated with
			// events pending. Here it can be, and the row is somewhere else.
			if key := (constraint{owner.OID, c.FK.Name}); !scanned[key] {
				scanned[key] = true
				if err := fullTableFKCheckLatest(ctx, owner, c.FK); err != nil {
					return err
				}
			}
			continue
		}
		ev := &fkEvent{owner: owner, stored: stored, ptr: c.row.ptr}
		alive, now, err := ev.storedRow(ctx)
		if err != nil {
			return err
		}
		if now != nil {
			vals, _, err := fkColValues(ctx, c.rel, stored.Columns, c.FK.Columns, now)
			if err != nil {
				return err
			}
			alive = slices.EqualFunc(vals, c.vals, datumEquals)
		}
		if !alive {
			continue
		}
		if err := lockReferencedRow(ctx, owner, stored, c.FK, c.vals); err != nil {
			return err
		}
	}
	return nil
}

// fullTableFKCheckLatest is fullTableFKCheck with a new snapshot.
func fullTableFKCheckLatest(ctx *Context, tbl *catalog.Table, fk catalog.ForeignKey) error {
	defer ctx.beginRIQuery(true)()
	return fullTableFKCheck(ctx, tbl, fk)
}

// fullTableFKCheck scans every row in childTbl and verifies each row's FK
// column values exist in the referenced parent table (RI_Initial_Check).
//
// childTbl is frequently the storage-less partitioned ROOT: the deferred-FK
// queue (fkEvent.run, operators_storage.go) and ALTER TABLE
// callers only ever know the FK owner's root name (FK definitions live only
// on the root), never the leaf a row was actually routed into. A root has
// zero physical blocks, so scanning only childTbl silently finds nothing —
// this is the M0134-0005h COMMIT-tier integrity gap. Mirror the sibling scans
// scanTableForMatchFKWait: scan childTbl itself (a no-op for
// a storage-less root, harmless/needed for a real table) THEN every
// allDescendants(childTbl) partition/inheritance descendant, so a violating
// row that lives only in a leaf partition (or a partition of a partition) is
// still found. Design 0134-0005 §14.6; probe tmp/ralph-handoffs/m0134-0005h-probe.
func fullTableFKCheck(ctx *Context, childTbl *catalog.Table, fk catalog.ForeignKey) error {
	if err := fullTableFKCheckRel(ctx, childTbl, childTbl, fk); err != nil {
		return err
	}
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		for _, child := range foreignKeyPartitions(im, childTbl, snapDetachEpoch(ctx)) {
			if err := fullTableFKCheckRel(ctx, childTbl, child, fk); err != nil {
				return err
			}
		}
	}
	return nil
}

// fullTableFKCheckRel scans every row of exactly leafTbl (no descendant
// expansion — that is fullTableFKCheck's job) and verifies each row's FK
// column values exist in the referenced parent table. Column positions are
// resolved from leafTbl.Columns (by name, via fkColValues), never from a
// caller's precomputed index, so a partition whose physical column order
// differs from the root's is still decoded correctly. ownerTbl is the FK's
// declaring table (the partitioned root, when leafTbl is a descendant) and is
// passed through to assertParentExists purely for constraint-name synthesis
// when fk.Name is unset — PG's per-leaf FK clone reuses the parent's
// autogenerated conname (Q5/Q6 of the probe), not one derived from the leaf.
func fullTableFKCheckRel(ctx *Context, ownerTbl, leafTbl *catalog.Table, fk catalog.ForeignKey) error {
	rel := ctx.Catalog.RelFileNode(leafTbl)
	cols := leafTbl.Columns
	return scanHeap(ctx, rel, cols, ctx.tupleVisible, func(_ storage.ItemPointer, _ storage.HeapTuple, row Row) (bool, error) {
		vals, allNull, err := fkColValues(ctx, rel, cols, fk.Columns, row)
		if err != nil || allNull {
			return false, err
		}
		return false, assertParentExists(ctx, ownerTbl, leafTbl, fk, vals)
	})
}

// cloneAndValidateAttachPartitionFKs clones every foreign key declared on a
// partitioned parent (parentTbl) onto a partition being attached (childTbl) and
// validates the partition's existing rows against the referenced table —
// mirroring PostgreSQL ATExecAttachPartition → CloneForeignKeyConstraints, which
// for each cloned referencing FK runs RI_Initial_Check over the new partition.
//
// The validation reuses fullTableFKCheck, whose per-row assertParentExists goes
// through the wait-aware scan (scanTableForMatchFKWait): if a matching parent
// row is being concurrently deleted (in-flight xmax), the attach blocks until
// that deleter commits/aborts (the spec's `<waiting ...>` step) and then either
// re-validates or raises 23503 once the referenced row is gone. The cloned FK
// carries the PARENT constraint's name so the violation reports
// `... violates foreign key constraint "<parent>_<col>_fkey"` exactly as PG.
//
// Only the referencing side is cloned here; the referenced-side per-partition
// constraint (`..._fkey_N`) and the lock-held-to-commit that lets a later
// parent DELETE block on an uncommitted attach are a separate slice (see the
// fk-partitioned-1 deferral). Scoped to a partitioned parent that actually has
// FKs, so non-FK partition attaches are unaffected.
func cloneAndValidateAttachPartitionFKs(ctx *Context, parentTbl, childTbl *catalog.Table) error {
	if parentTbl == nil || childTbl == nil {
		return nil
	}
	for _, pfk := range append(slices.Clip(parentTbl.ForeignKeys), parentForeignKeys(ctx, parentTbl)...) {
		// Resolve the parent constraint's reported name once, then carry it onto
		// the clone so the validation error names the parent constraint.
		clone := pfk
		clone.Name = fkConstraintName(parentTbl, pfk)
		// If the child already owns a constraint (of ANY kind — CHECK, FK,
		// PK/unique/exclusion) named like the parent's FK, disambiguate by
		// appending an incrementing suffix, mirroring PG's ChooseConstraintName
		// (postgres/src/backend/catalog/pg_constraint.c:513), invoked from
		// addFkConstraint (postgres/src/backend/commands/tablecmds.c:10748-10760)
		// when ConstraintNameIsUsed reports a collision in the relation's
		// constraint namespace.
		if constraintNameTaken(ctx, childTbl, clone.Name) {
			base := clone.Name
			for i := 1; ; i++ {
				candidate := base + "_" + strconv.Itoa(i)
				if !constraintNameTaken(ctx, childTbl, candidate) {
					clone.Name = candidate
					break
				}
			}
		}
		// Validate the partition's existing rows BEFORE recording the clone, so a
		// failed attach leaves no half-attached FK behind.
		if err := fullTableFKCheck(ctx, childTbl, clone); err != nil {
			return err
		}
		// Record the clone for ongoing enforcement of future INSERTs into the
		// partition (idempotent: skip if a same-named FK is already present).
		already := false
		for _, existing := range childTbl.ForeignKeys {
			if strings.EqualFold(existing.Name, clone.Name) {
				already = true
				break
			}
		}
		if !already {
			childTbl.ForeignKeys = append(childTbl.ForeignKeys, clone)
		}
	}
	return nil
}

// assertParentExists verifies that the parent table (fk.RefTable) contains a
// row whose reference columns match vals. Returns 23503 if not found.
//
// fkOwnerTbl is where the FK is declared (the partitioned parent for partition-
// routed INSERTs); its name is used to synthesise the auto-generated
// constraint name (`<owner>_<col>_fkey`).  reportTbl is the table whose name
// appears in the error MESSAGE — the routed leaf partition for partition-
// routed INSERTs.  Pass reportTbl==nil to default to fkOwnerTbl.  Matches
// upstream PG's `insert or update on table %q violates foreign key constraint
// %q` shape, where %q-table is the actual relation being written (leaf) and
// %q-constraint inherits the parent's autogenerated name.
func assertParentExists(ctx *Context, fkOwnerTbl *catalog.Table, reportTbl *catalog.Table, fk catalog.ForeignKey, vals []Datum) error {
	parentTbl, refCols := referencedKey(ctx, fk)
	if parentTbl == nil {
		return nil // referenced table not found (CREATE TABLE out of order) — skip
	}
	// Wait-aware: when a matching parent row's xmax is in-flight, block until
	// that updater commits or aborts, then either re-scan or surface a
	// moved-partition error (M0100-0005q).
	found, err := scanTableForMatchFKWait(ctx, parentTbl, refCols, vals, 0)
	if err != nil || found {
		return err
	}
	return errNoReferencedRow(ctx, fkOwnerTbl, reportTbl, fk, vals, parentTbl)
}

// lockReferencedRow is the query of RI_FKey_check: it looks for the row that a
// new row of the foreign key refers to and locks it FOR KEY SHARE, so that it
// stays until this transaction ends. The errors are those of assertParentExists.
func lockReferencedRow(ctx *Context, owner, stored *catalog.Table, fk catalog.ForeignKey, vals []Datum) error {
	parent, refCols := referencedKey(ctx, fk)
	if parent == nil {
		return nil
	}
	defer ctx.beginRIQuery(parent.PartitionMethod != "")()
	found, err := lockRowWithKey(ctx, parent, refCols, vals)
	if err != nil || found {
		return err
	}
	return errNoReferencedRow(ctx, owner, stored, fk, vals, parent)
}

// referencedKey returns the table that fk refers to, if it exists, and the
// columns there.
func referencedKey(ctx *Context, fk catalog.ForeignKey) (*catalog.Table, []string) {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil, nil
	}
	parent := im.ReferencedTable(&fk, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if parent == nil {
		return nil, nil
	}
	if len(fk.RefColumns) > 0 {
		return parent, fk.RefColumns
	}
	return parent, pkColumns(ctx, parent)
}

func errNoReferencedRow(ctx *Context, owner, stored *catalog.Table, fk catalog.ForeignKey, vals []Datum, parent *catalog.Table) error {
	if stored == nil {
		stored = owner
	}
	name := ""
	if stored != nil {
		name = stored.Name
	}
	return (&ExecError{
		Code: "23503",
		Message: fmt.Sprintf("insert or update on table %q violates foreign key constraint %q",
			name, fkConstraintName(owner, fk)),
		Detail: fmt.Sprintf("Key (%s)=(%s) is not present in table %q.",
			strings.Join(fk.Columns, ", "), fkValsForDetail(ctx, owner, fk.Columns, vals), parent.Name),
	}).aboutConstraint(stored, fkConstraintName(owner, fk))
}

// fkConstraintName synthesises the auto-generated PG constraint name
// `<table>_<col>_fkey` when the catalog has no explicit name. The
// referencing table's name is used (not the referenced table) — matches
// upstream's ChooseConstraintName for inline `col REFERENCES ...`
// declarations.
func fkConstraintName(childTbl *catalog.Table, fk catalog.ForeignKey) string {
	// Honour an explicitly recorded constraint name. For inline/table FKs goopg
	// already stores the auto-generated <table>_<col>_fkey name at CREATE TABLE
	// time, so this is identical to the synthesised result in the common case;
	// it additionally preserves a user-given CONSTRAINT name and a cloned
	// parent-partition FK name (ATTACH PARTITION carries the parent's
	// constraint name onto the child for the validation error). DU-002 / fk-partitioned-1.
	if fk.Name != "" {
		return fk.Name
	}
	tbl := ""
	if childTbl != nil {
		tbl = childTbl.Name
	}
	col := ""
	if len(fk.Columns) > 0 {
		col = fk.Columns[0]
	}
	return fmt.Sprintf("%s_%s_fkey", tbl, col)
}

// checkFkeyPermissions requires REFERENCES on the referenced table or on each
// of its key columns.
func checkFkeyPermissions(ctx *Context, fk catalog.ForeignKey) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || ctx.NonSuperuserRole == "" {
		return nil
	}
	ref := im.ReferencedTable(&fk, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if ref == nil {
		return nil
	}
	role, want := currentRoleOID(im, ctx), []privWant{{letter: 'x'}}
	obj := relationACLObject(im, ref, ref.OID)
	if aclAnyHeld(im, role, obj, want) {
		return nil
	}
	cols := fk.RefColumns
	if len(cols) == 0 {
		for _, idx := range im.IndexesOnTable(ref, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			if idx.Primary {
				cols = idx.Columns
			}
		}
	}
	for _, name := range cols {
		i := slices.IndexFunc(ref.Columns, func(c catalog.Column) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 || !aclAnyHeld(im, role, columnACLObject(im, obj, ref, int16(ref.Columns[i].Ordinal+1)), want) {
			return permissionDeniedFor("table", ref.Name)
		}
	}
	if len(cols) > 0 {
		return nil
	}
	return permissionDeniedFor("table", ref.Name)
}

// checkReferencedIndex refuses a foreign key whose referenced columns have no
// other unique index than an invalid one (transformFkeyGetPrimaryKey,
// transformFkeyCheckAttrs): a key could be there twice.
func checkReferencedIndex(ctx *Context, fk catalog.ForeignKey) error {
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	ref := im.ReferencedTable(&fk, dbOid)
	if ref == nil {
		return nil
	}
	invalid := false
	for _, idx := range im.IndexesOnTable(ref, dbOid) {
		match := idx.Primary
		if len(fk.RefColumns) > 0 {
			match = idx.Unique && !idx.HasPredicate && len(idx.Columns) == len(fk.RefColumns)
			for _, c := range fk.RefColumns {
				match = match && slices.Contains(idx.Columns, c)
			}
		}
		if match && !idx.Invalid {
			return nil
		}
		invalid = invalid || match
	}
	if !invalid {
		return nil
	}
	if len(fk.RefColumns) == 0 {
		return &ExecError{Code: "42704", Message: fmt.Sprintf("there is no primary key for referenced table \"%s\"", ref.Name)}
	}
	return &ExecError{Code: "42830",
		Message: fmt.Sprintf("there is no unique constraint matching given keys for referenced table \"%s\"", ref.Name)}
}

// checkFKColumnTypeCompatibility verifies that the referencing column type is
// compatible with the referenced column type.  For user-defined enum types the
// types must be identical; for other types no check is performed (implicit
// casts handled at query time).  Called at CREATE TABLE time.
func checkFKColumnTypeCompatibility(ctx *Context, childTbl *catalog.Table, fk catalog.ForeignKey, refColTypeName string, pos int) error {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	// Only check if the referencing column is a known enum type.
	if _, isEnum := im.LookupEnum(refColTypeName); !isEnum {
		return nil
	}
	// Look up the referenced table.
	refTbl := im.ReferencedTable(&fk, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if refTbl == nil {
		return nil
	}
	// Determine referenced column name.
	refColName := ""
	if len(fk.RefColumns) > 0 {
		refColName = fk.RefColumns[0]
	} else {
		for _, idx := range ctx.Catalog.IndexesOnTable(refTbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			if idx.Primary && len(idx.Columns) > 0 {
				refColName = idx.Columns[0]
				break
			}
		}
	}
	if refColName == "" {
		return nil
	}
	// Find the referenced column type.
	referencedTypeName := ""
	for _, col := range refTbl.Columns {
		if strings.EqualFold(col.Name, refColName) {
			referencedTypeName = col.Type.Name
			break
		}
	}
	if referencedTypeName == "" {
		return nil
	}
	// Both sides must be the same enum type.
	if strings.EqualFold(refColTypeName, referencedTypeName) {
		return nil
	}
	constraintName := fkConstraintName(childTbl, fk)
	childColName := ""
	if len(fk.Columns) > 0 {
		childColName = fk.Columns[0]
	}
	return &ExecError{
		Code: "42804",
		Pos:  pos,
		Message: fmt.Sprintf(
			"foreign key constraint %q cannot be implemented",
			constraintName),
		Detail: fmt.Sprintf(
			"Key columns %q of the referencing table and %q of the referenced table are of incompatible types: %s and %s.",
			childColName, refColName, refColTypeName, referencedTypeName),
	}
}

// fkValsForDetail renders FK column values for the PostgreSQL-style DETAIL
// line `Key (col)=(val) is not present in table "<parent>".`
func fkValsForDetail(ctx *Context, tbl *catalog.Table, colNames []string, vals []Datum) string {
	var sb strings.Builder
	for i, v := range vals {
		if i > 0 {
			sb.WriteString(", ")
		}
		if v.IsNull() {
			sb.WriteString("null")
			continue
		}
		// Each key value goes through its column type's output function,
		// as ri_ReportViolation does (M0146-0083). A column the table does
		// not carry keeps the old DateStyle-aware time rendering.
		if tbl != nil && i < len(colNames) {
			if idx := fkColumnIndexes(tbl.Columns, colNames[i:i+1]); len(idx) == 1 && idx[0] >= 0 {
				sb.WriteString(detailValueText(ctx, tbl.Columns[idx[0]].Type, v))
				continue
			}
		}
		if v.Kind == KindTime {
			style, order := dateStyleFromCtx(ctx)
			sb.WriteString(formatTimeDatumDateStyle(v, style, order, timeZoneFromCtx(ctx)))
			continue
		}
		sb.WriteString(v.Format())
	}
	return sb.String()
}

// allDescendants returns all partition/inheritance descendants of tbl
// (direct children, their children, etc.) in breadth-first order.
// Multi-level partition hierarchies (e.g. trunc_a → trunc_a2 → trunc_a21)
// require this recursive expansion so FK scans find leaf partition data.
// allDescendants returns every inheritance / partition descendant of tbl,
// pruned to those VISIBLE to the snapshot identified by snapEpoch. A partition
// child stamped DetachPendingEpoch != 0 that became detach-pending at or before
// the snapshot (snapEpoch >= DetachPendingEpoch) is omitted AND its subtree is
// not descended into — mirroring the planner's collectAllPartitionLeaves /
// catalog.VisiblePartitionChildren so FK existence scans against a
// concurrently-detached partition see the same row set as ordinary queries.
// Pass snapEpoch == 0 to disable detach filtering (e.g. when no snapshot epoch
// is established). Design 0118-0060 (M0118-0008, detach-partition-concurrently-2).
func allDescendants(im *catalog.InMemory, tbl *catalog.Table, snapEpoch uint64) []*catalog.Table {
	var out []*catalog.Table
	queue := []*catalog.Table{tbl}
	// visited guards against inheritance/partition cycles. PostgreSQL forbids
	// cycles (ALTER TABLE ... ATTACH PARTITION raises "circular inheritance not
	// allowed"), but goopg's ATTACH validation has a gap and can silently
	// register a back-edge; without the visited set the M0134-0002 C9
	// descendant walk below would never terminate on such a graph (BFS without
	// dedup re-queues the cycle forever, growing `out` until the cgroup OOM-kills
	// the server). On acyclic graphs the dedup changes nothing observable — PG's
	// find_all_inheritors dedups too (pg_inherits.c:282-324, via a hash table).
	visited := map[uint32]bool{tbl.OID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		kids := append([]*catalog.Table(nil), im.InheritanceChildren(cur.OID, catalog.NamespaceDBOid(cur.DBOid))...)
		kids = append(kids, im.PartitionChildren(cur.OID, catalog.NamespaceDBOid(cur.DBOid))...)
		for _, k := range kids {
			if k != nil && k.DetachPendingEpoch != 0 && snapEpoch >= k.DetachPendingEpoch {
				continue // detach-pending and invisible to this snapshot — skip subtree
			}
			if visited[k.OID] {
				continue
			}
			visited[k.OID] = true
			out = append(out, k)
			queue = append(queue, k)
		}
	}
	return out
}

// snapDetachEpoch returns the epoch used to filter detach-pending partition
// children out of FK existence scans. Unlike ordinary queries (which expand the
// partition set against their own snapshot epoch, ctx.Snap.PartitionDetachEpoch,
// so a REPEATABLE READ transaction whose snapshot predates the detach still sees
// the partition), a referential-integrity existence check observes the CURRENT
// detach state regardless of the enforcing transaction's isolation level: in
// PostgreSQL the RI trigger query runs under the latest snapshot, so a row that
// lives only in a concurrently-detached (detach-pending) partition is invisible
// to the FK check the instant the detach is marked — even under REPEATABLE READ,
// where a cursor/SELECT on the referenced table can still see that very row
// (detach-partition-concurrently-4: "Trying to insert into a partially detached
// partition is rejected … even under REPEATABLE READ mode"). Returns the global
// mvcc.CurrentPartitionDetachEpoch(). Design 0118-0062 (M0118-0008,
// detach-partition-concurrently-4).
func snapDetachEpoch(_ *Context) uint64 {
	return transam.CurrentPartitionDetachEpoch()
}

// foreignKeyPartitions are the relations beside tbl that hold the rows of a
// foreign key on or to tbl: its partitions. The queries of ri_triggers.c read a
// table that is not partitioned with ONLY, without its inheritance children.
func foreignKeyPartitions(im *catalog.InMemory, tbl *catalog.Table, snapEpoch uint64) []*catalog.Table {
	if tbl.PartitionMethod == "" {
		return nil
	}
	return allDescendants(im, tbl, snapEpoch)
}

// lockForRICheck locks the tables that a check of a foreign key reads in the
// mode of ri_triggers.c.
func lockForRICheck(ctx *Context, tbl *catalog.Table, partitions []*catalog.Table) error {
	if err := ctx.acquireRelLockMaybeTransient(ctx.Catalog.RelFileNode(tbl), lmgr.RowShareLock); err != nil {
		return err
	}
	for _, p := range partitions {
		if err := ctx.acquireRelLockMaybeTransient(ctx.Catalog.RelFileNode(p), lmgr.RowShareLock); err != nil {
			return err
		}
	}
	if ctx.TxnMgr != nil && ExclusiveLockEpoch() != ctx.LockEpoch {
		// Somebody may have put the rows into a new file since the snapshot.
		ctx.riSnapshot()
	}
	return nil
}

// lockRowWithKey is lockMatchingRow for a unique key of tbl.
func lockRowWithKey(ctx *Context, tbl *catalog.Table, cols []string, vals []Datum) (bool, error) {
	return lockMatchingRow(ctx, tbl, keyPartitions(ctx, tbl, cols, vals), cols, vals)
}

// keyPartitions are the partitions of tbl that can have a row with a unique key:
// the one for the key, or all if that is not known.
func keyPartitions(ctx *Context, tbl *catalog.Table, cols []string, vals []Datum) []*catalog.Table {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || tbl.PartitionMethod == "" {
		return nil
	}
	all := foreignKeyPartitions(im, tbl, snapDetachEpoch(ctx))
	key := make(Row, len(tbl.Columns))
	for i := range key {
		key[i] = NullDatum
	}
	for i, at := range fkColumnIndexes(tbl.Columns, cols) {
		if at >= 0 {
			key[at] = vals[i]
		}
	}
	if leaf, err := routeToAnyPartition(tbl, key, im, ctx); err == nil && leaf != nil && slices.Contains(all, leaf) {
		return []*catalog.Table{leaf}
	}
	return all
}

// lockMatchingRow is the query of the foreign key triggers for one row,
//
//	SELECT 1 FROM tbl WHERE cols = vals FOR KEY SHARE
//
// where partitions are those of tbl to look at. It runs with ctx.Snap.
func lockMatchingRow(ctx *Context, tbl *catalog.Table, partitions []*catalog.Table, cols []string, vals []Datum) (bool, error) {
	if err := lockForRICheck(ctx, tbl, partitions); err != nil {
		return false, err
	}
	for _, t := range append([]*catalog.Table{tbl}, partitions...) {
		if t.PartitionMethod != "" {
			continue // it has no rows itself
		}
		if found, err := lockMatchingRowOf(ctx, t, cols, vals); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func lockMatchingRowOf(ctx *Context, tbl *catalog.Table, cols []string, vals []Datum) (found bool, err error) {
	rel := ctx.Catalog.RelFileNode(tbl)
	o := &lockRowsOp{ctx: ctx, lockStrength: storage.HeapXmaxKeyShrLock, lockRelName: tbl.Name,
		plan: &optimizer.LockRows{Locks: []optimizer.LockedRel{{Table: tbl}}}}
	at := fkColumnIndexes(tbl.Columns, cols)
	lock := func(ptr storage.ItemPointer) (bool, error) {
		newest, followed, skipped, err := o.stampLock(rel, ptr)
		if err != nil || skipped {
			return false, err
		}
		if !followed {
			return true, nil
		}
		row, err := o.refetchRow(rel, newest)
		if err != nil || row == nil {
			return false, err
		}
		return fkRowMatchesAt(ctx, rel, tbl.Columns, at, row, vals)
	}
	tree, key := openFKIndex(ctx, tbl, cols, vals)
	if tree == nil {
		err = scanHeap(ctx, rel, tbl.Columns, ctx.tupleVisible, func(ptr storage.ItemPointer, _ storage.HeapTuple, row Row) (bool, error) {
			same, err := fkRowMatchesAt(ctx, rel, tbl.Columns, at, row, vals)
			if same {
				found, err = lock(ptr)
			}
			return found, err
		})
		return found, err
	}
	// No index page may be held while the lock is waited for.
	var ptrs []storage.ItemPointer
	err = scanFKIndex(ctx, rel, tree, key, func(ptr storage.ItemPointer, _ storage.HeapTuple) bool {
		ptrs = append(ptrs, ptr)
		return true
	})
	for i := 0; err == nil && !found && i < len(ptrs); i++ {
		found, err = lock(ptrs[i])
	}
	return found, err
}

// crosscheckSees says whether the transaction's own snapshot sees the version at
// ptr, if a query runs with a newer one (beginRIQuery).
func (c *Context) crosscheckSees(rel storage.RelFileNode, ptr storage.ItemPointer) (bool, error) {
	if c.riCrosscheck == nil {
		return true, nil
	}
	s, err := c.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
	if err != nil {
		return false, err
	}
	s.RLock()
	tup, err := storage.PageGetHeapTuple(s.Page(), ptr.Offset)
	s.RUnlock()
	c.Pool.Unpin(s)
	if err != nil {
		return false, unreadableTuple(rel, ptr, err)
	}
	return heapTupleVisible(&tup.Header, c.riCrosscheck, c.Tx.XID, c.TxnMgr, c.CmdID, c.comboStore(), c.MultiXact), nil
}

// detachPartitionFKRefCheck implements RI_PartitionRemove_Check
// (ri_triggers.c): when a partition on the REFERENCED side of a foreign key is
// detached, any referencing row whose key value routes to that partition would
// be orphaned, so the detach must fail. PostgreSQL runs this right after marking
// the partition detach-pending; goopg runs it BEFORE MarkPartitionDetachPending
// so routeToPartition still resolves the (not-yet-pending) child instead of
// filtering it out by snapshot epoch. The error names the per-partition cloned
// constraint <fkname>_<N>, where N is the child's 1-based ordinal among the
// parent's partition children — PostgreSQL's ChooseConstraintName dedup suffix
// for the cloned action-trigger constraint. Design 0118-0060
// (M0118-0008 detach-partition-concurrently-2).
func detachPartitionFKRefCheck(ctx *Context, parentTbl, childTbl *catalog.Table) error {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || parentTbl == nil || childTbl == nil {
		return nil
	}
	// 1-based ordinal of the detaching child among the parent's partition
	// children (PG appends this as the cloned-constraint dedup suffix).
	suffix := 0
	for i, c := range im.PartitionChildren(parentTbl.OID, catalog.NamespaceDBOid(parentTbl.DBOid)) {
		if c != nil && c.OID == childTbl.OID {
			suffix = i + 1
			break
		}
	}
	for _, fkTbl := range im.AllTables(ctxSeqDBOid(ctx)) {
		if fkTbl == nil {
			continue
		}
		for _, fk := range fkTbl.ForeignKeys {
			if !fk.References(parentTbl) {
				continue
			}
			violating, verr := scanRefTableForDetachedPartitionMatch(ctx, im, fkTbl, fk, parentTbl, childTbl)
			if verr != nil {
				return verr
			}
			if violating == nil {
				continue
			}
			cname := fkConstraintName(fkTbl, fk)
			if fk.Name != "" {
				cname = fk.Name
			}
			if suffix > 0 {
				cname = fmt.Sprintf("%s_%d", cname, suffix)
			}
			return (&ExecError{
				Code: "23503",
				Message: fmt.Sprintf("removing partition %q violates foreign key constraint %q",
					childTbl.Name, cname),
				Detail: fmt.Sprintf("Key (%s)=(%s) is still referenced from table %q.",
					strings.Join(fk.Columns, ", "), fkValsForDetail(ctx, fkTbl, fk.Columns, violating), fkTbl.Name),
			}).aboutConstraint(fkTbl, cname)
		}
	}
	return nil
}

// scanRefTableForDetachedPartitionMatch scans the referencing table fkTbl for
// the first visible row whose (non-null) FK key value routes to childTbl under
// parentTbl's partition scheme. Returns the matched FK column values, or nil
// when no such row exists. Mirrors the SELECT fk JOIN pk WHERE <partconstraint>
// query in RI_PartitionRemove_Check.
func scanRefTableForDetachedPartitionMatch(ctx *Context, im *catalog.InMemory, fkTbl *catalog.Table, fk catalog.ForeignKey, parentTbl, childTbl *catalog.Table) ([]Datum, error) {
	// Referenced parent columns, in FK-column order.
	refCols := fk.RefColumns
	if len(refCols) == 0 {
		refCols = pkColumns(ctx, parentTbl)
	}
	if len(refCols) != len(fk.Columns) {
		return nil, nil
	}
	// Precompute parent column indexes for the referenced columns.
	parentIdx := make([]int, len(refCols))
	for i, rc := range refCols {
		parentIdx[i] = -1
		for j, col := range parentTbl.Columns {
			if strings.EqualFold(col.Name, rc) {
				parentIdx[i] = j
				break
			}
		}
		if parentIdx[i] < 0 {
			return nil, nil // referenced column not found — cannot route
		}
	}
	rel := ctx.Catalog.RelFileNode(fkTbl)
	cols := fkTbl.Columns
	var found []Datum
	err := scanHeap(ctx, rel, cols, ctx.tupleVisible, func(_ storage.ItemPointer, _ storage.HeapTuple, row Row) (bool, error) {
		// MATCH SIMPLE: a row with a NULL refers to nothing.
		vals, _, err := fkColValues(ctx, rel, cols, fk.Columns, row)
		if err != nil || slices.ContainsFunc(vals, Datum.IsNull) {
			return false, err
		}
		// A parent-shaped row with the key; one that lands in the detaching
		// child is a violation.
		parentRow := make(Row, len(parentTbl.Columns))
		for i := range parentRow {
			parentRow[i] = NullDatum
		}
		for i := range vals {
			parentRow[parentIdx[i]] = vals[i]
		}
		dest, err := routeToAnyPartition(parentTbl, parentRow, im, ctx)
		if err != nil {
			return false, err
		}
		if dest != nil && dest.OID == childTbl.OID {
			found = vals
		}
		return found != nil, nil
	})
	return found, err
}

// fkPendingRef carries identity of a matched-but-blocked FK parent row so
// the wait+retry loop in scanTableForMatchFKWait can (a) wait on the updater
// XID and (b) detect the moved-to-another-partition sentinel on the same slot
// after the updater commits.  M0100-0005q.
type fkPendingRef struct {
	xid  storage.TransactionID
	rel  storage.RelFileNode
	blk  storage.BlockNumber
	slot uint16
}

// scanRelForFKMatch surfaces the
// (xid, rel, blk, slot) of the first matched parent row whose xmax is in-flight
// (a non-self transaction in the live active set, ignoring lock-only xmax).
//
// Returns:
//   - (true, nil, err): a "clean" matching row (xmax invalid / committed / aborted
//     / lock-only) was found — the FK check passes immediately, no wait required.
//   - (false, &p, nil): no clean match; the matching row's xmax is an in-flight
//     non-self updater — caller must wait, then either re-scan or raise the
//     moved-partition error if the recorded slot now carries the sentinel.
//   - (false, nil, nil): no matching row found — FK violation; caller emits 23503.
//
// Why prefer clean matches: PostgreSQL's RI_FKey_check uses SELECT FOR KEY
// SHARE, which serialises only against actual key-changing UPDATEs.  If any
// visible matching row has no in-flight updater, it satisfies the FK
// immediately without serialising.  When all matching rows are being updated,
// the lock waits for the updater, mirroring our wait+retry loop.
// findFKCoveringUniqueIndex returns the first unique (or primary key) btree
// index on tbl whose key columns are exactly colNames (order-independent —
// PG requires an FK's referenced columns to be backed by such a constraint,
// tablecmds.c transformFkeyCheckAttrs), or nil when none is found (e.g. the
// index has not been created on this cluster yet), in which case the caller
// falls back to the unindexed scan. M0142-0003g.
func findFKCoveringUniqueIndex(ctx *Context, tbl *catalog.Table, colNames []string) *catalog.Index {
	if ctx == nil || ctx.Catalog == nil || tbl == nil {
		return nil
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if (!idx.Unique && !idx.Primary) || idx.HasPredicate || len(idx.Columns) != len(colNames) {
			continue
		}
		covers := true
		for _, c := range colNames {
			found := false
			for _, ic := range idx.Columns {
				if ic != "" && strings.EqualFold(ic, c) {
					found = true
					break
				}
			}
			if !found {
				covers = false
				break
			}
		}
		if covers {
			return idx
		}
	}
	return nil
}

// fkProbeKeyForIndex encodes vals (aligned to colNames) into idx's btree
// SEARCH key via ctx.indexRowProbeKey — the SAME probe-key builder
// checkUniqueIndexesForInsert uses — by placing each value at its column's
// position in a scratch row, rather than risking a second, divergent
// encoder for the same on-disk key format. This matters concretely: an
// index can be keyed in either the "blob" format (encodeIndexKeyFromCols
// alone) or PG's real index-tuple format (pgIndexTupleKey, when
// ctx.pgIndexKeyDesc(idx) is non-nil) — calling encodeIndexKeyFromCols
// directly here would silently build the wrong key shape for the latter
// and every RangeScan would report a false "not found". Returns nil when a
// value is NULL (NULLs are absent from btree unique-index entries; caller
// must fall back to the heap scan) or a column can't be resolved.
// M0142-0003g.
func fkProbeKeyForIndex(ctx *Context, idx *catalog.Index, tbl *catalog.Table, colNames []string, vals []Datum) []byte {
	row := make(Row, len(tbl.Columns))
	matched := 0
	for i, name := range colNames {
		for j := range tbl.Columns {
			if strings.EqualFold(tbl.Columns[j].Name, name) {
				row[j] = vals[i]
				matched++
				break
			}
		}
	}
	if matched != len(colNames) {
		return nil
	}
	key, err := ctx.indexRowProbeKey(idx, tbl.Columns, row)
	if err != nil || key == nil {
		return nil
	}
	return key
}

// fkPendingOutcome classifies an already-visible, already-key-matched parent
// tuple: is the FK match clean (no in-flight key-changing modification) or
// must the caller wait for a pending xmax? Shared by the indexed probe
// (scanIndexForFKMatch) and the unindexed fallback (scanRelForFKMatchSeq) so
// the multixact / key-changing-wait semantics can never diverge between the
// two scan strategies (pattern_sibling_paths_must_agree). Extracted verbatim
// from the pre-M0142-0003g scanRelForFKMatch body.
func fkPendingOutcome(ctx *Context, tuple storage.HeapTuple, rel storage.RelFileNode, blk storage.BlockNumber, slotIdx uint16) (clean bool, pending *fkPendingRef) {
	// Decide whether to wait on the updater.  For an updater-bearing
	// multixact xmax (IS_MULTI set, LOCK_ONLY clear) the raw t_xmax is a
	// MultiXactId, not a transaction id — resolve the updater member
	// before any single-transaction test, and never record a MultiXactId
	// as the xid to wait on.
	//
	// FK enforcement performs the equivalent of SELECT ... FOR KEY SHARE
	// on the matched parent row.  A KEY SHARE lock conflicts ONLY with a
	// key-changing modification of that row — a key UPDATE or a DELETE
	// (MultiXactStatusUpdate) — and is COMPATIBLE with a concurrent
	// no-key UPDATE (StatusNoKeyUpdate) as well as with pure row locks.
	// So we wait on the matched row's in-flight xmax only when it
	// represents a key-changing modification; a no-key updater leaves the
	// referenced key intact and the FK is satisfied immediately, without
	// serialising (upstream RI_FKey_check; isolation spec fk-deadlock).
	xmax := tuple.Header.Xmax
	infomask := tuple.Header.Infomask
	effXmax := xmax
	isLockOnly := storage.IsHeapTupleLockOnly(infomask)
	keyChanging := false
	if storage.IsHeapTupleXmaxMulti(infomask) && !isLockOnly {
		effXmax = multixactUpdaterXID(ctx.MultiXact, xmax)
		if effXmax == storage.InvalidTransactionID {
			// Only lockers (or an unknown multi / no store): lock
			// holders do not delete the matched row, so this is a
			// clean FK match just like a lock-only xmax.
			isLockOnly = true
		} else {
			keyChanging = multixactUpdaterIsKeyChanging(ctx.MultiXact, xmax)
		}
	} else if !isLockOnly && xmax != storage.InvalidTransactionID {
		keyChanging = fkXmaxIsKeyChanging(tuple.Header,
			storage.ItemPointer{Block: blk, Offset: slotIdx})
	}
	if effXmax == storage.InvalidTransactionID || isLockOnly || !keyChanging ||
		ctx.isOwnXID(effXmax) || ctx.TxnMgr == nil || !ctx.TxnMgr.IsXIDActive(effXmax) {
		// Clean match: no in-flight key-changing modification — FK is
		// satisfied (FOR KEY SHARE is compatible with the in-flight
		// no-key update / pure lock, if any).
		return true, nil
	}
	// Pending: record only the first encountered.
	return false, &fkPendingRef{xid: effXmax, rel: rel, blk: blk, slot: slotIdx}
}

// scanIndexForFKMatch is the index-probe twin of scanRelForFKMatchSeq: an
// exact-key btree lookup instead of a full parent-heap scan, replacing the
// O(child rows * parent-scan distance) cost that made ADD CONSTRAINT FOREIGN
// KEY infeasible once the parent exceeded a few hundred rows (M0142-0003f
// found this: partsupp/part, child 800k/parent 200k, did not finish in
// several minutes). The per-tuple visibility/wait decision is delegated to
// fkPendingOutcome so it stays identical to the unindexed path. Mirrors
// uniqueCheckWithWait's scanOnce structure: pin/lock/read/unlock before
// inspecting the tuple header, which is a value copy safe to read unlocked.
func scanIndexForFKMatch(ctx *Context, rel storage.RelFileNode, tree *nbtree.BTree, key []byte) (bool, *fkPendingRef, error) {
	var pending *fkPendingRef
	found := false
	err := scanFKIndex(ctx, rel, tree, key, func(ptr storage.ItemPointer, tuple storage.HeapTuple) bool {
		clean, pend := fkPendingOutcome(ctx, tuple, rel, ptr.Block, ptr.Offset)
		if clean {
			found = true
			return false
		}
		if pending == nil {
			pending = pend
		}
		return true
	})
	if err != nil {
		return false, nil, err
	}
	return found, pending, nil
}

// scanFKIndex calls fn for the visible rows that have the key in the index, until
// it returns false. An index page is locked meanwhile.
func scanFKIndex(ctx *Context, rel storage.RelFileNode, tree *nbtree.BTree, key []byte, fn func(ptr storage.ItemPointer, tuple storage.HeapTuple) bool) error {
	return tree.RangeScan(key, key, func(_ []byte, ptr storage.ItemPointer) (bool, error) {
		if err := checkInterrupts(ctx); err != nil {
			return false, err
		}
		s, perr := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: ptr.Block})
		if perr != nil {
			return false, perr
		}
		s.RLock()
		// The index entry references the chain ROOT line pointer. After a
		// HOT update the root member is dead and the live version sits
		// deeper in the same-page chain, so visibility must be evaluated
		// per member — reading only the root reports a false no-match for
		// a perfectly live parent (the fk-contention regression, M0143-0010).
		var tuple storage.HeapTuple
		var slot uint16
		visible := false
		eachHeapChainMember(s.Page(), ptr.Offset, func(t storage.HeapTuple, mslot uint16) bool {
			if !ctx.tupleVisible(&t.Header) {
				return true // invisible member — try its HOT successor
			}
			tuple, slot, visible = t, mslot, true
			return false
		})
		s.RUnlock()
		ctx.Pool.Unpin(s)
		return !visible || fn(storage.ItemPointer{Block: ptr.Block, Offset: slot}, tuple), nil
	})
}

// openFKIndex returns the unique index on colNames and the key of vals in it, or
// nil if there is none that can be used.
func openFKIndex(ctx *Context, tbl *catalog.Table, colNames []string, vals []Datum) (*nbtree.BTree, []byte) {
	idx := findFKCoveringUniqueIndex(ctx, tbl, colNames)
	if idx == nil {
		return nil, nil
	}
	key := fkProbeKeyForIndex(ctx, idx, tbl, colNames, vals)
	if key == nil {
		return nil, nil
	}
	tree, err := openIndexBTree(ctx, idx, ctx.Catalog.IndexRelFileNode(idx))
	if err != nil {
		return nil, nil
	}
	return tree, key
}

// scanRelForFKMatchSeq is the unindexed full-heap-scan fallback, used when no
// unique index covers colNames (or the probe key can't be built, e.g. a NULL
// value). Behaviour is unchanged from the pre-M0142-0003g scanRelForFKMatch
// except the per-tuple wait decision now goes through fkPendingOutcome (see
// its doc comment) and a cancellation check was added to the block loop —
// pg_terminate_backend previously had no effect on an in-flight scan here.
func scanRelForFKMatchSeq(ctx *Context, tbl *catalog.Table, colNames []string, vals []Datum) (bool, *fkPendingRef, error) {
	rel := ctx.Catalog.RelFileNode(tbl)
	cols := tbl.Columns
	colIdx := fkColumnIndexes(cols, colNames)
	found := false
	var pending *fkPendingRef
	err := scanHeap(ctx, rel, cols, ctx.tupleVisible, func(ptr storage.ItemPointer, tuple storage.HeapTuple, row Row) (bool, error) {
		if same, err := fkRowMatchesAt(ctx, rel, cols, colIdx, row, vals); err != nil || !same {
			return false, err
		}
		clean, pend := fkPendingOutcome(ctx, tuple, rel, ptr.Block, ptr.Offset)
		if pending == nil {
			pending = pend
		}
		found = clean
		return found, nil
	})
	if found || err != nil {
		return found, nil, err
	}
	return false, pending, nil
}

// scanRelForFKMatch finds whether a live parent row exists in tbl matching
// colNames==vals, for FK enforcement (INSERT-time fkEvent.run and ADD
// CONSTRAINT-time fullTableFKCheckRel). When a unique index covers exactly
// colNames — which PG's own FK-creation rule guarantees whenever the FK was
// actually creatable — the lookup is an O(log parent rows) index probe
// instead of the O(parent rows) full heap scan the pre-M0142-0003g version
// always did: fullTableFKCheckRel's O(child rows) outer loop combined with
// an O(parent rows) inner scan made validating a large-table FK
// (partsupp/part: child 800k, parent 200k) infeasible, let alone
// lineitem's 6M rows. Falls back to scanRelForFKMatchSeq when no covering
// index exists or the probe key can't be built (e.g. a partial-NULL
// multi-column FK value).
func scanRelForFKMatch(ctx *Context, tbl *catalog.Table, colNames []string, vals []Datum) (bool, *fkPendingRef, error) {
	if tree, key := openFKIndex(ctx, tbl, colNames, vals); tree != nil {
		return scanIndexForFKMatch(ctx, ctx.Catalog.RelFileNode(tbl), tree, key)
	}
	return scanRelForFKMatchSeq(ctx, tbl, colNames, vals)
}

// scanTableForMatchFKWait says whether tbl has a visible row where the named
// columns match the given values, with row-level wait semantics for FK
// validation (M0100-0005q).  When the scan finds a matching
// parent row whose xmax is from an in-flight non-self transaction, it waits
// for that transaction to commit or abort, then either:
//   - raises 40001 "tuple to be locked was already moved to another partition
//     due to concurrent update" when the updater committed a cross-partition
//     UPDATE and stamped the moved-partition sentinel on the old slot, or
//   - refreshes the snapshot and re-scans (covers updater abort and
//     same-partition UPDATEs that may or may not preserve the FK key).
//
// pos is the AST position used for the error.  Pass 0 if unavailable.
func scanTableForMatchFKWait(ctx *Context, tbl *catalog.Table, colNames []string, vals []Datum, pos int) (bool, error) {
	children := keyPartitions(ctx, tbl, colNames, vals)
	if err := lockForRICheck(ctx, tbl, children); err != nil {
		return false, err
	}
	for {
		// Scan parent.
		found, pending, err := scanRelForFKMatch(ctx, tbl, colNames, vals)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
		// Then all partition/inheritance descendants (recursive) — return on
		// first clean match, accumulate the first pending xmax we see.
		// Recursive expansion is required for multi-level partition trees.
		for _, child := range children {
			cfound, cpending, cerr := scanRelForFKMatch(ctx, child, colNames, vals)
			if cerr != nil {
				return false, cerr
			}
			if cfound {
				return true, nil
			}
			if pending == nil && cpending != nil {
				pending = cpending
			}
		}
		if pending == nil {
			return false, nil
		}
		// Wait for the in-flight updater.
		if err := waitForXact(ctx, pending.xid); err != nil {
			return false, err
		}
		// Refresh the snapshot so the next scan iteration sees the updater's
		// committed changes (or skips its aborted ones).  Done BEFORE the
		// move-sentinel check because we need snapshot.HasAborted to filter
		// out aborted updaters — sentinel bytes are stamped at UPDATE-time,
		// not commit-time, so they persist across ROLLBACK and would
		// otherwise produce a spurious error.
		if ctx.TxnMgr != nil {
			if snap, serr := ctx.TxnMgr.SnapshotFor(ctx.Tx); serr == nil {
				ctx.Snap = snap.Clone()
			}
		}
		// Cross-partition move detection: only when the updater committed.
		// Walk the UPDATE chain (not just the recorded slot) because a row
		// updated multiple times in the same xact only carries the sentinel
		// on the final in-xact version's t_ctid.  M0100-0005n / M0100-0005q.
		if !ctx.Snap.HasAborted(pending.xid) &&
			epqChainCheckMovedPartition(ctx, pending.rel, pending.blk, pending.slot) {
			return false, errMovedToAnotherPartition(pos)
		}
		// RR / Serializable: the FK's FOR KEY SHARE lock encountered a parent row
		// that a concurrent transaction key-changed (DELETE or key UPDATE — only
		// such xmaxes are recorded as pending, never a no-key update or pure
		// locker) and that transaction has now committed.  Under REPEATABLE READ /
		// SERIALIZABLE the lock cannot silently walk the update chain past our
		// snapshot, so PostgreSQL surfaces 40001 rather than re-evaluating: see
		// heap_lock_tuple's HeapTupleUpdated → ERRCODE_T_R_SERIALIZATION_FAILURE.
		// Under READ COMMITTED we fall through and re-scan, which finds the row
		// gone (DELETE) and lets the caller emit the 23503 FK violation, or
		// re-finds a still-matching version (isolation spec fk-partitioned-2).
		if ctx.Tx.Isolation != transam.IsolationReadCommitted &&
			ctx.TxnMgr != nil && !ctx.TxnMgr.HasAbortedXID(pending.xid) {
			return false, &ExecError{
				Code:    "40001",
				Message: "could not serialize access due to concurrent update",
			}
		}
	}
}

// fkColValues extracts the FK column values from a row, returning
// (vals, allNull). allNull is true when every FK column value is NULL. rel is
// where the out-of-line values of the row are.
func fkColValues(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, fkCols []string, row Row) (vals []Datum, allNull bool, err error) {
	vals = make([]Datum, len(fkCols))
	allNull = true
	for i, name := range fkCols {
		for j, c := range cols {
			if strings.EqualFold(c.Name, name) {
				if j < len(row) {
					if vals[i], err = DetoastAttr(ctx, rel, c, row[j]); err != nil {
						return nil, false, err
					}
					if !row[j].IsNull() {
						allNull = false
					}
				}
				break
			}
		}
	}
	return vals, allNull, nil
}

// fkRowMatches reports whether a row's named columns equal the given values.
// fkColumnIndexes resolves FK column NAMES to their positions in cols.
//
// review/260831 EO1-11: fkRowMatches did this name match per FK column PER ROW,
// and its callers run it over every row of a full table scan, so a cascade over
// an n-row child table did n × len(fkCols) × len(cols) EqualFold comparisons to
// answer a question that does not change between rows. The resolution is
// hoisted out of the scan loop; -1 marks a name the table does not have, which
// is what the old "not found" arm returned false for.
func fkColumnIndexes(cols []catalog.Column, fkCols []string) []int {
	idx := make([]int, len(fkCols))
	for i, name := range fkCols {
		idx[i] = -1
		for j, c := range cols {
			if strings.EqualFold(c.Name, name) {
				idx[i] = j
				break
			}
		}
	}
	return idx
}

// fkRowMatchesAt reports whether row's FK columns (given as PRE-RESOLVED
// positions, see fkColumnIndexes) all equal vals. A position of -1 — a column
// name the table does not have — is a non-match, as it was when the name
// lookup happened inline.
func fkRowMatchesAt(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, idx []int, row Row, vals []Datum) (bool, error) {
	if len(idx) != len(vals) {
		return false, nil
	}
	for i, j := range idx {
		if j < 0 || j >= len(row) {
			return false, nil
		}
		v, err := DetoastAttr(ctx, rel, cols[j], row[j])
		if err != nil || !datumEquals(v, vals[i]) {
			return false, err
		}
	}
	return true, nil
}

// pkColumns returns the primary-key column names for tbl, in index-key order,
// by scanning its indexes for the one with Primary = true.
//
// This is goopg's port of the column half of transformFkeyGetPrimaryKey
// (postgres/src/backend/commands/tablecmds.c:13382), which builds the
// referenced-column list "from the indkey definition" of the index marked
// indisprimary. It backs the `RefColumns == nil` convention on
// catalog.ForeignKey ("empty = use parent PK"): an FK whose REFERENCES clause
// omitted the column list resolves through here.
//
// It used to IGNORE the indexes entirely and return tbl.Columns[0] — the
// table's first column — despite a doc comment that already described the
// index scan (M0134-0171). That silently produced three wrong answers:
// a multi-column PK yielded 1 of N columns, so the arity mismatch made every
// valid row fail its FK check; a single-column PK that was not the first
// column enforced the FK against the WRONG column; and only the
// PK-is-column-1 case was accidentally right, which is why the single-column
// regress coverage never caught it.
//
// Returns nil when tbl has no primary key. Callers that resolve at DDL time
// raise 42704 ("there is no primary key for referenced table") for that case,
// per tablecmds.c:13437; the runtime callers below treat nil as "cannot
// resolve" and fall through to their existing not-found handling.
func pkColumns(ctx *Context, tbl *catalog.Table) []string {
	if ctx == nil || ctx.Catalog == nil || tbl == nil {
		return nil
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if idx.Primary {
			return append([]string(nil), idx.Columns...)
		}
	}
	return nil
}

// datumEquals compares two Datums for FK match purposes.
// NULL != anything (handled at the call site via allNull check).
func datumEquals(a, b Datum) bool {
	if a.IsNull() || b.IsNull() {
		return false
	}
	a.Flags &^= flagNegativeZero | flagFloatExp
	b.Flags &^= flagNegativeZero | flagFloatExp
	return a.Format() == b.Format()
}

// rowValueTypeName is the type to give a value of a column in SQL text made for
// its row. A char(n) is bpchar there: char alone is char(1), which cuts it.
func rowValueTypeName(t catalog.Type) string {
	name := t.Name
	if len(t.Args) > 0 && (name == "char" || name == "character") {
		name = "bpchar"
	}
	if t.IsArray {
		name += "[]"
	}
	return name
}

// checksByName lists the CHECK constraints of tbl in the order they are tested
// in, which is that of their names (CheckConstraintCmp).
func checksByName(tbl *catalog.Table) []int {
	order := make([]int, len(tbl.CheckConstraints))
	for i := range order {
		order[i] = i
	}
	if len(order) > 1 && len(tbl.NamedChecks) == len(order) {
		slices.SortStableFunc(order, func(a, b int) int {
			return strings.Compare(tbl.NamedChecks[a].Name, tbl.NamedChecks[b].Name)
		})
	}
	return order
}

// checkConstraints evaluates all CHECK constraints on tbl for the given row.
// Returns SQLSTATE 23514 (check_violation) if any constraint fails. M0097-0014.
func checkConstraints(ctx *Context, tbl *catalog.Table, row Row) error {
	if len(tbl.CheckConstraints) == 0 {
		return nil
	}
	// Build FROM clause with actual column values so the planner can
	// resolve column names. Format:
	//   SELECT (expr) FROM (VALUES (v1::t1, v2::t2,...)) AS _chk(c1, c2,...)
	colNames := make([]string, len(tbl.Columns))
	for i, col := range tbl.Columns {
		colNames[i] = pgQuoteIdent(col.Name)
	}
	// tableoid is the only system column a CHECK expression may reference
	// (validateCheckExprSystemColumns, operators_ddl.go, rejects every other
	// one at DDL time). Bind it here as an extra synthetic column so such
	// expressions resolve against the planner instead of failing to plan —
	// previously that plan error was silently swallowed by the `continue`
	// below, so a CHECK referencing tableoid was accepted at DDL time but
	// never enforced at INSERT (M0134-0005aa, PG oracle:
	// postgres/src/backend/parser/parse_relation.c scanNSItemForColumn).
	colNames = append(colNames, "tableoid")
	colNamesJoined := strings.Join(colNames, ", ")

	for _, ci := range checksByName(tbl) {
		exprSQL := tbl.CheckConstraints[ci]
		if exprSQL == "" {
			continue
		}
		// Skip not enforced constraint. Mirrors PG's ExecRelCheck, which
		// never builds an ExprState for a check with ccenforced=false
		// (postgres/src/backend/executor/execMain.c:1813-1815).
		if ci < len(tbl.NamedChecks) && tbl.NamedChecks[ci].NotEnforced {
			continue
		}
		// Build actual-value from clause for this row. The values ride as
		// bound parameters ($1, $2, …), not as interpolated text: a Datum's
		// Format() output is a DISPLAY rendering, not necessarily a literal
		// that re-parses to the same value in its own type. A `date` column
		// under a CHECK constraint made that concrete — Format() renders
		// "05-06-2020", which the re-parse rejects, so a valid INSERT died
		// with XX000 "could not evaluate check constraint"
		// (review/260831-2 EO1-9). Parameters skip the render/re-parse round
		// trip entirely.
		colVals := make([]string, len(tbl.Columns))
		params := make([]Datum, 0, len(tbl.Columns))
		for i, col := range tbl.Columns {
			typeName := rowValueTypeName(col.Type)
			if i < len(row) && !row[i].IsNull() {
				params = append(params, row[i])
				colVals[i] = fmt.Sprintf("$%d::%s", len(params), typeName)
			} else {
				colVals[i] = "NULL::" + typeName
			}
		}
		colVals = append(colVals, fmt.Sprintf("%d::oid", tbl.OID))
		rowFrom := " FROM (VALUES (" + strings.Join(colVals, ", ") + ")) AS _chk(" + colNamesJoined + ")"
		fullSQL := "SELECT (" + exprSQL + ")" + rowFrom
		// Every failure from here down used to `continue`, silently passing
		// the row instead of enforcing (or even reporting) an unevaluable
		// CHECK constraint. That is the durable half of M0134-0005aa: the
		// tableoid binding above fixes ONE cause of an unevaluable CHECK,
		// but any other cause must still be loud, not silently skipped.
		unevaluable := func(stage string, cause error) error {
			// An error of the expression is the user's (ExecRelCheck adds nothing).
			var ee *ExecError
			if errors.As(cause, &ee) && !strings.HasPrefix(ee.Code, "XX") {
				return ee
			}
			var pe *optimizer.PlanError // folded while planning
			if errors.As(cause, &pe) && strings.HasPrefix(pe.Code, "22") {
				return &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Context: pe.Context}
			}
			name := ""
			if ci < len(tbl.NamedChecks) {
				name = tbl.NamedChecks[ci].Name
			}
			return &ExecError{
				Code: "XX000",
				Message: fmt.Sprintf("internal error: could not evaluate check constraint %q on relation %q (%s): %v",
					name, tbl.Name, stage, cause),
			}
		}
		stmts, err := parser.Parse(fullSQL)
		if err != nil {
			return unevaluable("parse", err)
		}
		if len(stmts) == 0 {
			return unevaluable("parse", fmt.Errorf("no statement produced"))
		}
		plan, err := optimizer.Plan(stmts[0], storedPlanCatalog(ctx))
		if err != nil {
			return unevaluable("plan", err)
		}
		op, err := buildStatementScoped(plan)
		if err != nil {
			return unevaluable("build", err)
		}
		synthCtx := *ctx
		synthCtx.Params = params
		if err := op.Open(&synthCtx); err != nil {
			op.Close()
			return unevaluable("open", err)
		}
		slot, err2 := op.Next()
		// Read slot data BEFORE Close (Close releases the backing row memory).
		var result Datum
		hasResult := false
		if err2 == nil && slot != nil {
			sr := slotRow(slot)
			if len(sr) > 0 {
				result = sr[0]
				hasResult = true
			}
		}
		op.Close()
		if !hasResult {
			if err2 != nil {
				return unevaluable("next", err2)
			}
			return unevaluable("next", fmt.Errorf("evaluation produced no result"))
		}
		// NULL check result → pass (SQL NULL is not a constraint failure)
		if result.IsNull() {
			continue
		}
		if result.Kind == KindBool && !result.BoolValue() {
			// PostgreSQL always names the violated constraint and appends a
			// "Failing row contains (…)" DETAIL line. The constraint name is
			// recovered from the parallel NamedChecks slice (index i ↔ index i
			// with CheckConstraints); anonymous constraints have an empty name
			// and fall back to the unnamed wording. M0097-0023.
			name := ""
			if ci < len(tbl.NamedChecks) {
				name = tbl.NamedChecks[ci].Name
			}
			msg := fmt.Sprintf("new row for relation %q violates check constraint", tbl.Name)
			if name != "" {
				msg = fmt.Sprintf("new row for relation %q violates check constraint %q", tbl.Name, name)
			}
			return (&ExecError{
				Code:    "23514",
				Message: msg,
				Detail:  formatRowForDetail(ctx, tbl.Columns, row),
			}).aboutConstraint(tbl, name)
		}
	}
	return nil
}

// checkDomainConstraintsForRow enforces the NOT NULL and CHECK constraints
// declared on a domain type against every domain-typed column in row.
// PostgreSQL wraps every domain-typed column assignment in a CoerceToDomain
// execution node that re-validates the domain's constraints on every
// INSERT/UPDATE (execExprInterp.c ExecEvalConstraintNotNull /
// ExecEvalConstraintCheck), not merely at CREATE TABLE time or on an
// explicit `::domain` cast (expr.go's CastExpr arm already covers the latter,
// but a column simply *declared* with a domain type bypassed both). M0122-0005
// (deferral ledger 2026-07-06 "domain constraint enforcement gap").
func checkDomainConstraintsForRow(ctx *Context, cols []catalog.Column, row Row) error {
	return checkDomainsOf(ctx, cols, row, func(*catalog.Column) bool { return true })
}

// checkDomainsOf is checkDomainConstraintsForRow for some columns.
func checkDomainsOf(ctx *Context, cols []catalog.Column, row Row, include func(*catalog.Column) bool) error {
	if ctx == nil || ctx.Catalog == nil {
		return nil
	}
	types, err := domainColumns(ctx, cols)
	if err != nil {
		return err
	}
	for _, dc := range types {
		if dc.col >= len(row) || !include(&cols[dc.col]) {
			continue
		}
		v := row[dc.col]
		switch {
		case dc.domain != nil:
			err = dc.domain.check(ctx, v)
		case !v.IsNull():
			_, err = typedFieldInput(ctx, dc.typ, string(v.AppendValueText(nil)), 0)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkRowConstraintsForWrite enforces column NOT NULL, table CHECK, and
// domain NOT NULL/CHECK constraints against a fully-materialized row before it
// is written by an UPDATE (or upsert DO UPDATE). insertOp.Next already runs
// this same trio inline for INSERT; UPDATE's several write paths
// (updateOp.Next, updateViaIndex, updateRow) previously ran none of them,
// silently allowing NULLs into NOT NULL columns and values violating
// CHECK/domain constraints on UPDATE. M0122-0005 follow-up (deferral ledger
// 2026-07-06 "UPDATE enforces no table-level NOT NULL/CHECK constraints").
// cols/tbl must describe the row's own ordinal layout (the destination
// partition's columns for a partition-routed write). unchecked selects the
// columns whose domains are to be checked (uncheckedColumns).
func checkRowConstraintsForWrite(ctx *Context, tbl *catalog.Table, cols []catalog.Column, row Row, unchecked func(*catalog.Column) bool) error {
	for i, col := range cols {
		if col.NotNull && i < len(row) && row[i].IsNull() {
			return (&ExecError{
				Code:    "23502",
				Message: fmt.Sprintf("null value in column %q of relation %q violates not-null constraint", col.Name, tbl.Name),
				Detail:  formatRowForDetail(ctx, cols, row),
			}).aboutColumn(tbl, col.Name)
		}
	}
	if len(tbl.CheckConstraints) > 0 {
		if err := checkConstraints(ctx, tbl, row); err != nil {
			return err
		}
	}
	return checkDomainsOf(ctx, cols, row, unchecked)
}

// checkViewCheckOption evaluates a `WITH CHECK OPTION` view's defining WHERE
// qual (already resolved against the relation that changes by viewTarget.quals,
// so it evaluates directly against its row — no reparse needed, unlike
// checkConstraints' text-based CHECK constraints)
// against a row about to be written through it: the row being INSERTed, or
// the row an UPDATE's SET produced. Mirrors execMain.c's ExecWCOQual /
// WCO_VIEW_CHECK — NULL or FALSE is a violation, matching the same truthiness
// rule filterOp already uses. M0119-0004 slice-365 follow-up.
func checkViewCheckOption(ctx *Context, qual optimizer.Expr, viewNames []string, row Row) error {
	for i, name := range viewNames {
		one := qual
		if and, ok := qual.(*optimizer.BinaryOp); ok && i < len(viewNames)-1 {
			one, qual = and.Left, and.Right
		}
		v, err := evalExpr(one, row, ctx)
		if err != nil {
			return err
		}
		if v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
			return &ExecError{Code: "44000", Message: fmt.Sprintf("new row violates check option for view \"%s\"", name)}
		}
	}
	return nil
}
