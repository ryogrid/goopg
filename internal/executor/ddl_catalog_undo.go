package executor

import (
	"sync"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// recordCatalogChanges makes the statement run on a view of the catalog and
// of the publication registry that records how to reverse each change, for
// ROLLBACK and ROLLBACK TO (catalog/undo_journal.go). The returned function
// ends that, and fails if a transaction in progress has changed the same. inPlace says the statement changes the tables and indexes it
// looks up in place (altersRelationsInPlace). M0149-0001h1a25.
func recordCatalogChanges(ctx *Context, inPlace bool) func() error {
	sess, ok := ctx.Session.(*BasicSession)
	if !ok || !sess.TracksDDLUndo() {
		return func() error { return nil }
	}
	baseCatalog, basePubSub := ctx.Catalog, ctx.PubSub
	im, ok := baseCatalog.(*catalog.InMemory)
	if !ok {
		return func() error { return nil }
	}
	view := im.WithUndo(sess.RecordSavepointUndo)
	if tm, tx := ctx.TxnMgr, ctx.Tx; tm != nil && tx.Handle != 0 {
		view.Uncommitted(func(end func()) { tm.AtEnd(tx.Handle, func(transam.XactMarker) { end() }) })
	}
	if inPlace {
		view.TrackRelations()
	}
	ctx.Catalog = view
	if basePubSub != nil {
		ctx.PubSub = basePubSub.WithUndo(sess.RecordSavepointUndo)
		ctx.PubSub.Uncommitted(view)
	}
	return func() error {
		ctx.Catalog, ctx.PubSub = baseCatalog, basePubSub
		if undo := view.TrackedUndo(); undo != nil {
			sess.RecordSavepointUndo(undo)
		}
		if view.ConflictingChange() {
			return &ExecError{Code: "XX000", Message: "tuple concurrently updated"}
		}
		return nil
	}
}

// altersRelationsInPlace reports the statements that change the tables and
// indexes they look up in place. They hold a lock on those relations that
// conflicts with every other statement of the list, so what changed between
// the lookup and the statement's end is theirs.
func altersRelationsInPlace(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.AlterTableStmt,
		*parser.CreateTriggerStmt, *parser.DropTriggerStmt, *parser.AlterTriggerRenameStmt,
		*parser.CreatePolicyStmt, *parser.DropPolicyStmt, *parser.DropOwnedStmt,
		*parser.CreateRuleStmt, *parser.DropRuleStmt, *parser.AlterRuleRenameStmt,
		*parser.AlterTypeStmt, *parser.AlterDomainStmt, *parser.DropCompatStmt,
		*parser.AlterSchemaStmt, *parser.RefreshMatViewStmt:
		return true
	}
	return false
}

// commitsMidway reports the CONCURRENTLY statements. They run outside a
// transaction block in several transactions of their own, so a failure keeps
// what the earlier ones committed: CREATE INDEX CONCURRENTLY leaves an
// invalid index behind.
func commitsMidway(stmt parser.Stmt) bool {
	switch s := stmt.(type) {
	case *parser.CreateIndexStmt:
		return s.Concurrently
	case *parser.DropIndexStmt:
		return s.Concurrent
	case *parser.AlterTableStmt:
		for i := range s.Actions {
			if s.Actions[i].DetachConcurrently {
				return true
			}
		}
	}
	return false
}

// recordRoutineChanges reverses on ROLLBACK the in-place changes made to
// routines until the returned function is called.
func (o *ddlOp) recordRoutineChanges(rs *catalog.Routines, routines []*catalog.Routine) func() {
	sess, ok := o.ctx.Session.(*BasicSession)
	if !ok || !sess.TracksDDLUndo() {
		return func() {}
	}
	snap := rs.SnapshotRoutines(routines)
	return func() {
		if undo := snap.Undo(); undo != nil {
			sess.RecordSavepointUndo(undo)
		}
	}
}

// saveSequences records how to put the sequences registered under names, or
// their absence, back on ROLLBACK. It is called before the change. With
// rewrites the statement gives the sequence a new state (ALTER SEQUENCE other
// than OWNED BY writes a new relfilenode), so last_value reverts as well;
// otherwise a nextval keeps its effect, as in PostgreSQL.
func saveSequences(ctx *Context, rewrites bool, dbOid uint32, names ...string) {
	sess, ok := ctx.Session.(*BasicSession)
	if !ok || !sess.TracksDDLUndo() {
		return
	}
	// The statement's context is gone when the undo runs.
	later := &Context{Pool: ctx.Pool, WAL: ctx.WAL, Catalog: ctx.Catalog, CurrentDatabaseOid: ctx.CurrentDatabaseOid}
	for _, name := range names {
		key := seqKey(name, dbOid)
		undoRow := saveSyncMapEntry(&seqHeapTIDs, key)
		v, had := seqRegistry.Load(key)
		if !had {
			sess.RecordSavepointUndo(func() {
				seqRegistry.Delete(key)
				undoRow()
			})
			continue
		}
		s := v.(*seqState)
		undoState := s.save(rewrites)
		sess.RecordSavepointUndo(func() {
			undoState()
			seqRegistry.Store(key, s)
			undoRow()
			if rewrites {
				writeSequenceCounter(later, name, true)
			}
		})
	}
}

func saveSyncMapEntry(m *sync.Map, key string) func() {
	v, had := m.Load(key)
	return func() {
		if had {
			m.Store(key, v)
		} else {
			m.Delete(key)
		}
	}
}

// save returns the function putting the sequence's definition back, with its
// counter when counter is set.
func (s *seqState) save(counter bool) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := seqState{
		start: s.start, increment: s.increment, min: s.min, max: s.max, cache: s.cache, cycle: s.cycle,
		owner: s.owner, schema: s.schema, seqName: s.seqName, dataType: s.dataType, temporary: s.temporary,
		colSpelling: s.colSpelling, identityKind: s.identityKind,
	}
	current, called := s.current.Load(), s.called.Load()
	pageLogCnt, hasPageLogCnt := s.pageLogCnt, s.hasPageLogCnt
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.start, s.increment, s.min, s.max, s.cache, s.cycle = old.start, old.increment, old.min, old.max, old.cache, old.cycle
		s.owner, s.schema, s.seqName, s.dataType, s.temporary = old.owner, old.schema, old.seqName, old.dataType, old.temporary
		s.colSpelling, s.identityKind = old.colSpelling, old.identityKind
		if counter {
			s.current.Store(current)
			s.called.Store(called)
			s.pageLogCnt, s.hasPageLogCnt = pageLogCnt, hasPageLogCnt
		}
	}
}
