package catalog

import "github.com/goopg/goopg/internal/storage"

// On a running standby the replayed WAL changes the catalog heaps, and the
// catalog here follows by being read again from them. The new content is
// collected in a catalog of its own, so that no session sees half of it.

// NewForReload returns a catalog that has of c only what is not read from the
// heaps: the relations of the system.
func (c *InMemory) NewForReload() *InMemory {
	n := NewInMemory()
	c.rw.RLock()
	defer c.rw.RUnlock()
	st := n.live
	st.dbOid = c.live.dbOid
	st.nextOID = max(st.nextOID, c.live.nextOID)
	for db, ns := range c.live.namespaces {
		to := n.getOrCreateNS(db)
		tables := map[*Table]*Table{}
		for key, t := range ns.tables {
			if t.OID < FirstUserOID {
				cp := *t
				to.tables[key], tables[t] = &cp, &cp
			}
		}
		for key, idx := range ns.indexes {
			if t := tables[idx.Table]; t != nil && idx.OID < FirstUserOID {
				cp := indexOf(idx, t)
				to.indexes[key] = cp
				if to.byTable[t.OID] == nil {
					to.byTable[t.OID] = map[string]*Index{}
				}
				to.byTable[t.OID][key] = cp
			}
		}
	}
	return n
}

// FinishReload replaces the content of c by that of n, which NewForReload made
// and the caller filled. The handle n goes on as one on c: functions of its
// relations hold it.
func (c *InMemory) FinishReload(n *InMemory) {
	n.relidByFile.Range(func(k, v any) bool {
		c.relidByFile.Store(k, v)
		c.relidByFileUsed.Store(true)
		return true
	})
	c.catalogRowDBs.Clear()
	n.catalogRowDBs.Range(func(k, v any) bool { c.catalogRowDBs.Store(k, v); return true })
	if xid := n.indexHold.until.Load(); xid != 0 {
		c.HoldIndexUntil(storage.TransactionID(xid))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	old, st := c.live, n.live
	exists := map[uint32]bool{}
	for _, oid := range st.databaseOid {
		exists[NamespaceDBOid(oid)] = true
	}
	for db := range st.namespaces {
		if db >= FirstUserOID && db != DefaultDBOid && !exists[db] {
			delete(st.namespaces, db)
		}
	}
	st.nextOID = max(st.nextOID, old.nextOID)
	st.nextSystemViewOID = old.nextSystemViewOID
	st.tempNamespaces, st.attaches = old.tempNamespaces, old.attaches

	rs, from := old.routines, st.routines
	rs.mu.Lock()
	store := *from.live
	store.allocOID, store.advanceOID = rs.live.allocOID, rs.live.advanceOID
	*rs.live = store
	rs.mu.Unlock()
	st.routines = rs

	*old = *st
	c.storedRowTypes = n.storedRowTypes
	n.inMemoryState, n.catalogCommon, n.mu = old, c.catalogCommon, catalogLock{rw: &c.rw, version: &c.version}
	c.foreignRows.epoch.Add(1)
	c.plansOutdated()
}
