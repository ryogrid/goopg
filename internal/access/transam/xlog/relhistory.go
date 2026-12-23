package xlog

import (
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// Relation-definition history for logical decoding (M0149-0073c).
//
// PG decodes each change against the catalog as of that change: the
// reorder buffer installs a historic snapshot that includes the
// transaction's own catalog changes up to the change's command id
// (reorderbuffer.c ReorderBufferProcessTXN, SnapBuildProcessChange), so a
// row inserted into sch1.t1 before `ALTER SCHEMA sch1 RENAME TO sch2` in the
// same transaction is still published as sch1.t1 (100_bugs.pl).
//
// goopg's catalog is not versioned, and a transaction is decoded after it
// commits, when the catalog already carries every later DDL. While logical
// slots exist, each DDL statement therefore records the definitions it
// changed: CaptureRelationDefs before the statement runs,
// RecordRelationDefChanges after it succeeds, with the WAL insert position
// at that moment as the boundary. A change whose record ends at or before a
// boundary is decoded with the definition the boundary replaced
// (relationDefAt); a later change uses the next one, or the live catalog.
//
// A rolled-back DDL leaves its entries behind. They stay correct: the
// changes after it are rolled back too, and a change made after the
// rollback lies past the boundary and reads the restored live definition.
// Not covered: DDL run outside executeOneSimpleStmt (extended protocol,
// PL/pgSQL EXECUTE), and a concurrent transaction's change made between
// another transaction's uncommitted DDL and its commit (PG decodes it with
// the old definition; goopg with the new one). Both are ledgered.

// relHistoryCap bounds the versions kept per relation; the oldest go first.
const relHistoryCap = 32

type relDefVersion struct {
	// until is the WAL position of the DDL that replaced def: def
	// describes the relation for changes ending at or before it.
	until uint64
	def   *RelationDef
}

var relHistory = struct {
	mu sync.RWMutex
	m  map[*catalog.InMemory]map[uint32][]relDefVersion
}{m: map[*catalog.InMemory]map[uint32][]relDefVersion{}}

// CaptureRelationDefs returns the current definition of every table of
// database dbOid, the "before" half of a DDL statement's history entry.
func CaptureRelationDefs(c *catalog.InMemory, dbOid uint32) map[uint32]*RelationDef {
	if c == nil {
		return nil
	}
	tables := c.AllTables(dbOid)
	out := make(map[uint32]*RelationDef, len(tables))
	for _, t := range tables {
		if t.OID < catalog.FirstNormalObjectId {
			continue
		}
		out[t.OID] = relationDefFor(c, t, dbOid)
	}
	return out
}

// RecordRelationDefChanges compares before (from CaptureRelationDefs) with
// the catalog after the DDL statement and records, at WAL position lsn, the
// old definition of every relation the statement changed or dropped.
func RecordRelationDefChanges(c *catalog.InMemory, dbOid uint32, before map[uint32]*RelationDef, lsn uint64) {
	if c == nil || len(before) == 0 {
		return
	}
	after := CaptureRelationDefs(c, dbOid)
	relHistory.mu.Lock()
	defer relHistory.mu.Unlock()
	h := relHistory.m[c]
	if h == nil {
		h = map[uint32][]relDefVersion{}
		relHistory.m[c] = h
	}
	for oid, old := range before {
		if now, ok := after[oid]; ok && relationDefsEqual(old, now) {
			continue
		}
		v := append(h[oid], relDefVersion{until: lsn, def: old})
		if len(v) > relHistoryCap {
			v = v[len(v)-relHistoryCap:]
		}
		h[oid] = v
	}
}

// relationDefAt is the recorded definition of relation oid for a change
// whose record ends at lsn, or nil when the live catalog describes it.
func relationDefAt(c *catalog.InMemory, oid uint32, lsn uint64) *RelationDef {
	relHistory.mu.RLock()
	defer relHistory.mu.RUnlock()
	for _, v := range relHistory.m[c][oid] {
		if lsn <= v.until {
			return v.def
		}
	}
	return nil
}

// relationDefsEqual reports whether two definitions would produce the same
// Relation message and publication decision.
func relationDefsEqual(a, b *RelationDef) bool {
	if a.Schema != b.Schema || a.Name != b.Name || a.ReplIdent != b.ReplIdent ||
		a.NotPublishable != b.NotPublishable || len(a.Columns) != len(b.Columns) {
		return false
	}
	for i := range a.Columns {
		x, y := a.Columns[i], b.Columns[i]
		if x.Name != y.Name || x.Dropped != y.Dropped || x.NotNull != y.NotNull || x.Typmod != y.Typmod || x.ReplIdent != y.ReplIdent ||
			x.Generated != y.Generated || x.Type.IsArray != y.Type.IsArray || !strings.EqualFold(x.Type.Name, y.Type.Name) {
			return false
		}
	}
	return true
}

// CurrentAt is Current for a change whose record ends at lsn: a definition
// a later DDL replaced wins over the live catalog. changed reports that it
// differs from the definition last handed out, so the Relation message
// goes out again.
func (s *CatalogSnapshot) CurrentAt(r storage.RelFileNode, lsn uint64) (def *RelationDef, changed, ok bool) {
	if s.live != nil && lsn != 0 && r.RelOid >= catalog.FirstNormalObjectId {
		relid := s.live.RelidByRelfilenumber(r)
		if h := relationDefAt(s.live, relid, lsn); h != nil {
			s.mu.Lock()
			prev := s.rels[relid]
			s.rels[relid] = h
			s.mu.Unlock()
			return h, prev == nil || !relationDefsEqual(prev, h), true
		}
	}
	return s.Current(r)
}
