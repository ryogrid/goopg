package executor

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/storage"
)

// Offsets of the horizons in the columns of a pg_class and a pg_database row;
// all columns before them have a fixed length.
const (
	classFrozenOffset    = 136 // relfrozenxid, relminmxid
	databaseFrozenOffset = 84  // datfrozenxid, datminmxid
	databaseLimitOffset  = 80  // datconnlimit

	classPersistenceOffset = 118
	classKindOffset        = 119
)

// FrozenIDs are the oldest ids that a relation, a database or the cluster can
// have.
type FrozenIDs struct {
	XID   storage.TransactionID
	Multi multixact.MultiXactId
}

func (f *FrozenIDs) lower(g FrozenIDs) (xid, multi bool) {
	if xid = storage.XIDPrecedes(g.XID, f.XID); xid {
		f.XID = g.XID
	}
	if multi = multixact.Precedes(g.Multi, f.Multi); multi {
		f.Multi = g.Multi
	}
	return xid, multi
}

func readFrozenIDs(data []byte, off int) FrozenIDs {
	le := binary.LittleEndian
	return FrozenIDs{XID: storage.TransactionID(le.Uint32(data[off:])), Multi: multixact.MultiXactId(le.Uint32(data[off+4:]))}
}

// ClassFrozenIDs reads the relation's OID and horizons from the columns of a
// pg_class row.
func ClassFrozenIDs(cols []byte) (relOid uint32, ids FrozenIDs, ok bool) {
	if len(cols) < classFrozenOffset+8 {
		return 0, ids, false
	}
	return binary.LittleEndian.Uint32(cols), readFrozenIDs(cols, classFrozenOffset), true
}

// frozenStore reads and writes the horizons that the catalogs have.
type frozenStore struct {
	pool *storage.Pool
	mgr  *transam.Manager
	mxs  *multixact.Store
	// recount lets the horizons go back.
	recount bool
}

// next is the newest that a sane horizon can be.
func (s frozenStore) next() FrozenIDs {
	n := FrozenIDs{XID: s.mgr.NextXID(), Multi: multixact.FirstMultiXactId}
	if s.mxs != nil {
		n.Multi = s.mxs.Next()
	}
	return n
}

// forEach calls fn for the versions of rel's rows that can be seen now or once a
// transaction ends, with the page locked for reading, or for writing if write.
func (s frozenStore) forEach(rel storage.RelFileNode, write bool, fn func(slot *storage.Slot, line uint16, cols []byte) (stop bool, err error)) error {
	n, err := s.pool.NBlocks(rel)
	if err != nil {
		return err
	}
	onPage := func(blk storage.BlockNumber) (stop bool, err error) {
		slot, err := s.pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return false, err
		}
		defer s.pool.Unpin(slot)
		if write {
			slot.Lock()
			defer slot.Unlock()
		} else {
			slot.RLock()
			defer slot.RUnlock()
		}
		if storage.IsNew(slot.Page()) {
			return false, nil
		}
		err = storage.EachNormalTuple(slot.Page(), func(line uint16, _ int, tup []byte) error {
			if stop {
				return nil
			}
			ht, err := storage.ParseHeapTuple(tup)
			if err != nil {
				return err
			}
			if s.gone(ht.Header) {
				return nil
			}
			stop, err = fn(slot, line, tup[ht.Header.Hoff:])
			return err
		})
		return stop, err
	}
	for blk := storage.BlockNumber(0); blk < n; blk++ {
		if stop, err := onPage(blk); stop || err != nil {
			return err
		}
	}
	return nil
}

func (s frozenStore) gone(h storage.HeapTupleHeader) bool {
	aborted := h.Xmin == storage.InvalidTransactionID || !storage.HeapXminIsFrozen(h.Infomask) && s.mgr.IsAborted(h.Xmin)
	if aborted || h.Xmax == storage.InvalidTransactionID || h.Infomask&storage.HeapXmaxIsMulti != 0 || storage.IsHeapTupleLockOnly(h.Infomask) {
		return aborted
	}
	return !s.mgr.IsXIDActive(h.Xmax) && storage.XidCommitted != nil && storage.XidCommitted(h.Xmax)
}

// advance is heap_inplace_update for the two horizons at off in a row: they never
// go back, unless they are in the future and so wrong. It returns what the row
// has then.
func (s frozenStore) advance(slot *storage.Slot, line uint16, cols []byte, off int, to FrozenIDs) (now FrozenIDs, changed bool, err error) {
	now = readFrozenIDs(cols, off)
	next := s.next()
	if to.XID != now.XID && (storage.XIDPrecedes(now.XID, to.XID) || s.recount || storage.XIDPrecedes(next.XID, now.XID)) {
		now.XID, changed = to.XID, true
	}
	if to.Multi != now.Multi && (multixact.Precedes(now.Multi, to.Multi) || s.recount || multixact.Precedes(next.Multi, now.Multi)) {
		now.Multi, changed = to.Multi, true
	}
	if !changed {
		return now, false, nil
	}
	binary.LittleEndian.PutUint32(cols[off:], uint32(now.XID))
	binary.LittleEndian.PutUint32(cols[off+4:], uint32(now.Multi))
	tag := slot.Tag()
	return now, true, s.pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
		payload, err := xlog.EncodeHeapInplacePG(tag.Rel, tag.Block, line, cols, image)
		if err != nil {
			return 0, err
		}
		return s.pool.LogChangeRecord(payload)
	})
}

func classHeap(dbOid uint32) storage.RelFileNode {
	return storage.RelFileNode{DBOid: dbOid, RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
}

// updateRelation is vac_update_relstats' part for relfrozenxid and relminmxid.
func (s frozenStore) updateRelation(dbOid, relOid uint32, to FrozenIDs) (now FrozenIDs, err error) {
	now = to
	err = s.forEach(classHeap(dbOid), true, func(slot *storage.Slot, line uint16, cols []byte) (bool, error) {
		if len(cols) < classFrozenOffset+8 || binary.LittleEndian.Uint32(cols) != relOid {
			return false, nil
		}
		has, _, err := s.advance(slot, line, cols, classFrozenOffset, to)
		now.lower(has)
		return false, err
	})
	return now, err
}

// relation reads the horizons of a relation from its pg_class row.
func (s frozenStore) relation(dbOid, relOid uint32) (ids FrozenIDs, ok bool, err error) {
	err = s.forEach(classHeap(dbOid), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		if len(cols) < classFrozenOffset+8 || binary.LittleEndian.Uint32(cols) != relOid {
			return false, nil
		}
		has := readFrozenIDs(cols, classFrozenOffset)
		if !ok {
			ids, ok = has, true
		}
		ids.lower(has)
		return false, nil
	})
	return ids, ok, err
}

// databaseMu is LockDatabaseFrozenIds.
var databaseMu sync.Mutex

// updateDatabase is vac_update_datfrozenxid: datfrozenxid and datminmxid of a
// database become the oldest of its relations. tempLives says whether a
// temporary table still belongs to a session.
func (s frozenStore) updateDatabase(dbOid uint32, tempLives func(relOid uint32) bool) error {
	databaseMu.Lock()
	defer databaseMu.Unlock()
	// Where a new relation starts, whose row cannot be seen yet.
	oldest := newRelationIDs(s.mgr)
	next := s.next()
	bogus := false
	err := s.forEach(classHeap(dbOid), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		if len(cols) < classFrozenOffset+8 || !strings.ContainsRune("rmt", rune(cols[classKindOffset])) ||
			cols[classPersistenceOffset] == 't' && !tempLives(binary.LittleEndian.Uint32(cols)) {
			return false, nil
		}
		has := readFrozenIDs(cols, classFrozenOffset)
		if has.XID == storage.InvalidTransactionID || has.Multi == multixact.InvalidMultiXactId {
			return false, nil
		}
		bogus = storage.XIDPrecedes(next.XID, has.XID) || multixact.Precedes(next.Multi, has.Multi)
		oldest.lower(has)
		return bogus, nil
	})
	if err != nil || bogus {
		return err
	}
	// It has no row in pg_class.
	if rel := relSizeHeap(dbOid); s.pool.Exists(rel) {
		if oldest.XID, oldest.Multi, err = vacuum.OldestIDs(s.pool, rel, s.mxs, oldest.XID, oldest.Multi); err != nil {
			return err
		}
	}
	found := false
	err = s.forEach(pgDatabaseRel(), true, func(slot *storage.Slot, line uint16, cols []byte) (bool, error) {
		if len(cols) < databaseFrozenOffset+8 || binary.LittleEndian.Uint32(cols) != dbOid {
			return false, nil
		}
		found = true
		_, _, err := s.advance(slot, line, cols, databaseFrozenOffset, oldest)
		return false, err
	})
	if err == nil && !found {
		err = fmt.Errorf("could not find tuple for database %d", dbOid)
	}
	return err
}

// ClusterFrozenIDs are the oldest ids that a database can have and the databases
// that have them.
type ClusterFrozenIDs struct {
	FrozenIDs
	XIDDatabase, MultiDatabase uint32
}

// OldestFrozenIDs reads the cluster's horizons from pg_database, as
// vac_truncate_clog does. ok is false if they cannot be trusted.
func OldestFrozenIDs(pool *storage.Pool, mgr *transam.Manager, mxs *multixact.Store) (all ClusterFrozenIDs, ok bool, err error) {
	s := frozenStore{pool: pool, mgr: mgr, mxs: mxs}
	next := s.next()
	all.FrozenIDs = next
	found, bogus := false, false
	err = s.forEach(pgDatabaseRel(), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		if len(cols) < databaseFrozenOffset+8 {
			bogus = true
			return true, nil
		}
		// database_is_invalid_form: DROP DATABASE was interrupted.
		if int32(binary.LittleEndian.Uint32(cols[databaseLimitOffset:])) == -2 {
			return false, nil
		}
		found = true
		has, db := readFrozenIDs(cols, databaseFrozenOffset), binary.LittleEndian.Uint32(cols)
		bogus = bogus || has.XID < storage.FirstNormalTransactionID || has.Multi < multixact.FirstMultiXactId ||
			storage.XIDPrecedes(next.XID, has.XID) || multixact.Precedes(next.Multi, has.Multi)
		xid, multi := all.lower(has)
		if xid || all.XIDDatabase == 0 {
			all.XIDDatabase = db
		}
		if multi || all.MultiDatabase == 0 {
			all.MultiDatabase = db
		}
		return false, nil
	})
	return all, found && !bogus && err == nil, err
}

// DatabaseFrozenIDs reads datfrozenxid and datminmxid of a database.
func DatabaseFrozenIDs(pool *storage.Pool, mgr *transam.Manager, dbOid uint32) FrozenIDs {
	ids := FrozenIDs{storage.FirstNormalTransactionID, multixact.FirstMultiXactId}
	if !pool.Exists(pgDatabaseRel()) { // reading would create it
		return ids
	}
	s := frozenStore{pool: pool, mgr: mgr}
	err := s.forEach(pgDatabaseRel(), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		if len(cols) < databaseFrozenOffset+8 || binary.LittleEndian.Uint32(cols) != dbOid {
			return false, nil
		}
		ids = readFrozenIDs(cols, databaseFrozenOffset)
		return true, nil
	})
	if err != nil {
		slog.Warn("cannot read pg_database", "err", err)
	}
	return ids
}

// newRelationIDs is what a new relation starts with (AddNewRelationTuple).
func newRelationIDs(mgr *transam.Manager) FrozenIDs {
	return FrozenIDs{XID: mgr.OldestXmin(), Multi: mgr.OldestMulti()}
}

// startFrozenIDs sets the horizons of a relation that CREATE makes.
func startFrozenIDs(ctx *Context, tbl *catalog.Table) {
	if ctx.TxnMgr != nil {
		ids := newRelationIDs(ctx.TxnMgr)
		tbl.RelFrozenXID, tbl.RelMinMXID = ids.XID, ids.Multi
	}
}

// RecountFrozenIDs sets datfrozenxid and datminmxid of every database to what its
// tables have. A goopg before P14-34 left out the tables that no VACUUM had
// frozen.
func RecountFrozenIDs(pool *storage.Pool, mgr *transam.Manager, mxs *multixact.Store) error {
	s := frozenStore{pool: pool, mgr: mgr, mxs: mxs, recount: true}
	var dbs []uint32
	err := s.forEach(pgDatabaseRel(), false, func(_ *storage.Slot, _ uint16, cols []byte) (bool, error) {
		dbs = append(dbs, binary.LittleEndian.Uint32(cols))
		return false, nil
	})
	for _, db := range dbs {
		if err == nil && pool.Exists(classHeap(db)) {
			// No session has a temporary table at the start.
			err = s.updateDatabase(db, func(uint32) bool { return false })
		}
	}
	return err
}
