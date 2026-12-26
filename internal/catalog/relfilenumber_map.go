package catalog

import "github.com/goopg/goopg/internal/storage"

// The file number of a relation is not its OID once TRUNCATE, ALTER TABLE,
// REFRESH MATERIALIZED VIEW or REINDEX has given it a new file. Locks,
// predicate locks and logical decoding start from a RelFileNode and need the
// OID: PostgreSQL's RelidByRelfilenumber (utils/cache/relfilenumbermap.c).
//
// RelFileNode and IndexRelFileNode note each number they hand out that is not
// the OID, so every RelFileNode a caller can hold resolves. Entries are never
// removed: a statement can still hold the number a concurrent rewrite
// replaced, and WAL written before a rewrite names the old file. Numbers come
// from the OID counter, so one is not reused for another relation.

type relfilenumberKey struct{ db, file uint32 }

// noteRelfilenumber records that file number file of database dbOid belongs
// to relation oid.
func (s *catalogCommon) noteRelfilenumber(dbOid, file, oid uint32) {
	k := relfilenumberKey{dbOid, file}
	if v, ok := s.relidByFile.Load(k); ok && v.(uint32) == oid {
		return
	}
	s.relidByFile.Store(k, oid)
	s.relidByFileUsed.Store(true)
}

// NoteRelfilenumber records a former file number of relation oid, found in an
// older pg_class row.
func (c *InMemory) NoteRelfilenumber(dbOid, file, oid uint32) {
	if file != 0 && file != oid {
		c.noteRelfilenumber(dbOid, file, oid)
	}
}

// RelidByRelfilenumber is the OID of the relation (table, index or TOAST
// relation) whose file is or was rel; a number that was never replaced is the
// OID itself.
func (c *InMemory) RelidByRelfilenumber(rel storage.RelFileNode) uint32 {
	if c == nil || !c.relidByFileUsed.Load() {
		return rel.RelOid
	}
	if v, ok := c.relidByFile.Load(relfilenumberKey{rel.DBOid, rel.RelOid}); ok {
		return v.(uint32)
	}
	return rel.RelOid
}

// FileOID is the relfilenode naming t's storage: RelFileNodeOID once a rewrite
// gave it a new file, its OID otherwise.
func (t *Table) FileOID() uint32 {
	if t.RelFileNodeOID != 0 {
		return t.RelFileNodeOID
	}
	return t.OID
}
