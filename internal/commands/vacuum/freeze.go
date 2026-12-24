package vacuum

import (
	"encoding/binary"
	"log/slog"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// Cutoffs is VacuumCutoffs: what a VACUUM may freeze and what it has to.
type Cutoffs struct {
	// The table's values before this VACUUM; zero if they are not known.
	RelFrozenXID storage.TransactionID
	RelMinMXID   multixact.MultiXactId
	// Ids before these are of no running transaction and can be frozen.
	OldestXmin  storage.TransactionID
	OldestMxact multixact.MultiXactId
	// Ids before these must be frozen.
	FreezeLimit     storage.TransactionID
	MultiXactCutoff multixact.MultiXactId
	// Warnings say that something old holds the cutoffs back.
	Warnings []string
}

// oldest is the pair of trackers that end up as relfrozenxid and relminmxid.
type oldest struct {
	xid   storage.TransactionID
	multi multixact.MultiXactId
}

func (o *oldest) sawXID(xid storage.TransactionID) {
	if xid >= storage.FirstNormalTransactionID && storage.XIDPrecedes(xid, o.xid) {
		o.xid = xid
	}
}

func (o *oldest) sawMulti(multi multixact.MultiXactId) {
	if multi != multixact.InvalidMultiXactId && multixact.Precedes(multi, o.multi) {
		o.multi = multi
	}
}

func (o *oldest) merge(p oldest) {
	o.sawXID(p.xid)
	o.sawMulti(p.multi)
}

// freezer does the freezing of one VACUUM.
type freezer struct {
	cut Cutoffs
	mxs *multixact.Store
	// running and committed judge the members of a multi.
	running, committed func(storage.TransactionID) bool
	rel                storage.RelFileNode
	reported           bool // a multi without members was
}

// tupleFreeze is HeapTupleFreeze: the new fields of the tuple in a slot.
type tupleFreeze struct {
	slot                uint16
	off                 int
	xmax                uint32
	infomask2, infomask uint16
}

// header has the fields of a tuple that freezing reads.
type header struct {
	xmin, xmax          storage.TransactionID
	infomask2, infomask uint16
}

func readHeader(b []byte) header {
	le := binary.LittleEndian
	return header{xmin: storage.TransactionID(le.Uint32(b)), xmax: storage.TransactionID(le.Uint32(b[4:])),
		infomask2: le.Uint16(b[18:]), infomask: le.Uint16(b[20:])}
}

func (h header) xminFrozen() bool {
	return h.xmin < storage.FirstNormalTransactionID || storage.HeapXminIsFrozen(h.infomask)
}

func (h header) multi() bool    { return h.infomask&storage.HeapXmaxIsMulti != 0 }
func (h header) lockOnly() bool { return storage.IsHeapTupleLockOnly(h.infomask) }

// freezePage freezes the tuples of a pruned page if one of them has to be
// (heap_page_prune_and_freeze). It returns the changed slots and the oldest ids
// that the page still has. The caller holds the page's cleanup lock.
//
// A tuple that should be gone, because its xmin has aborted or its xmax has
// committed long ago, is an error in PostgreSQL (heap_pre_freeze_checks). Here it
// is left as it is and holds the table's relfrozenxid back.
func (f *freezer) freezePage(page storage.Page) (slots []uint16, left oldest, err error) {
	frozen := oldest{f.cut.OldestXmin, f.cut.OldestMxact}
	unfrozen := frozen
	required := false
	var plans []tupleFreeze
	err = storage.EachNormalTuple(page, func(slot uint16, off int, tup []byte) error {
		h := readHeader(tup)
		if f.shouldFreeze(h, &unfrozen) {
			required = true
		}
		plan := tupleFreeze{slot: slot, off: off, xmax: uint32(h.xmax), infomask2: h.infomask2, infomask: h.infomask}
		forced, err := f.prepare(h, &plan, &frozen)
		if err != nil {
			return err
		}
		required = required || forced
		if plan.xmax != uint32(h.xmax) || plan.infomask != h.infomask || plan.infomask2 != h.infomask2 {
			plans = append(plans, plan)
		}
		return nil
	})
	if err != nil {
		return nil, oldest{}, err
	}
	if !required {
		if len(plans) == 0 {
			return nil, frozen, nil
		}
		return nil, unfrozen, nil
	}
	le := binary.LittleEndian
	for _, p := range plans {
		le.PutUint32(page[p.off+4:], p.xmax)
		le.PutUint16(page[p.off+18:], p.infomask2)
		le.PutUint16(page[p.off+20:], p.infomask)
		slots = append(slots, p.slot)
	}
	return slots, frozen, nil
}

// prepare is heap_prepare_freeze_tuple. seen gets the ids that the plan leaves in
// the tuple.
func (f *freezer) prepare(h header, plan *tupleFreeze, seen *oldest) (forced bool, err error) {
	if !h.xminFrozen() {
		if storage.XIDPrecedes(h.xmin, f.cut.OldestXmin) && f.didCommit(h.xmin, h.infomask&storage.HeapXminCommitted != 0) {
			plan.infomask |= storage.HeapXminFrozen
		} else {
			seen.sawXID(h.xmin)
		}
	}
	clearXmax := func() {
		plan.xmax = 0
		plan.infomask = plan.infomask&^storage.HeapXmaxBits | storage.HeapXmaxInvalid
		plan.infomask2 &^= storage.HeapHotUpdated | storage.HeapKeysUpdated
	}
	switch {
	case h.multi():
		return f.prepareMulti(h, plan, seen, clearXmax)
	case h.xmax < storage.FirstNormalTransactionID:
	case storage.XIDPrecedes(h.xmax, f.cut.OldestXmin) && (h.lockOnly() || !f.didCommit(h.xmax, h.infomask&storage.HeapXmaxCommitted != 0)):
		clearXmax()
	default:
		seen.sawXID(h.xmax)
	}
	return false, nil
}

// prepareMulti is FreezeMultiXactId and what heap_prepare_freeze_tuple does with
// its result.
func (f *freezer) prepareMulti(h header, plan *tupleFreeze, seen *oldest, clearXmax func()) (forced bool, err error) {
	multi := multixact.MultiXactId(h.xmax)
	old := multixact.Precedes(multi, f.cut.OldestMxact)
	if multi == multixact.InvalidMultiXactId || old && h.lockOnly() {
		clearXmax()
		return true, nil
	}
	var members []multixact.Member
	known := false
	if f.mxs != nil {
		members, known = f.mxs.Members(multi)
	}
	if !known {
		if h.lockOnly() {
			clearXmax()
			return true, nil
		}
		// Whether the row is deleted cannot be told: goopg did not always write
		// its multis to disk.
		if !f.reported {
			f.reported = true
			slog.Warn("VACUUM keeps rows whose MultiXactId is not known", "relfilenode", f.rel.RelOid, "db", f.rel.DBOid, "multi", multi)
		}
		seen.sawMulti(multi)
		return false, nil
	}
	if !old && !multixact.Precedes(multi, f.cut.MultiXactCutoff) {
		within := *seen
		keep := true
		for _, m := range members {
			if storage.XIDPrecedes(m.Xid, f.cut.FreezeLimit) {
				keep = false
				break
			}
			within.sawXID(m.Xid)
		}
		if keep {
			within.sawMulti(multi)
			*seen = within
			return false, nil
		}
	}
	var kept []multixact.Member
	var updater storage.TransactionID
	lockers, committed := false, false
	for _, m := range members {
		running := f.running(m.Xid)
		if !m.Status.IsUpdate() {
			if running {
				kept, lockers = append(kept, m), true
			}
			continue
		}
		if committed = !running && f.didCommit(m.Xid, false); !running && !committed {
			continue
		}
		updater = m.Xid
		kept = append(kept, m)
		if storage.XIDPrecedes(m.Xid, f.cut.OldestXmin) {
			// The prune left a version that it could have removed.
			seen.sawMulti(multi)
			for _, m := range members {
				seen.sawXID(m.Xid)
			}
			return false, nil
		}
	}
	switch {
	case len(kept) == 0:
		clearXmax()
	case updater != storage.InvalidTransactionID && !lockers:
		plan.infomask &^= storage.HeapXmaxBits
		if committed {
			plan.infomask |= storage.HeapXmaxCommitted
		}
		plan.xmax = uint32(updater)
		seen.sawXID(updater)
	default:
		id, err := f.mxs.CreateFromMembers(kept)
		if err != nil {
			return false, err
		}
		mask, mask2 := multixact.HintBits(kept)
		plan.infomask = plan.infomask&^storage.HeapXmaxBits | mask
		plan.infomask2 = plan.infomask2&^storage.HeapKeysUpdated | mask2
		plan.xmax = uint32(id)
		seen.sawMulti(id)
		for _, m := range kept {
			seen.sawXID(m.Xid)
		}
	}
	return true, nil
}

// shouldFreeze is heap_tuple_should_freeze: whether the tuple has an id that must
// not stay. seen gets all its ids.
func (f *freezer) shouldFreeze(h header, seen *oldest) (must bool) {
	xid := func(x storage.TransactionID) {
		if x >= storage.FirstNormalTransactionID {
			seen.sawXID(x)
			must = must || storage.XIDPrecedes(x, f.cut.FreezeLimit)
		}
	}
	if !h.xminFrozen() {
		xid(h.xmin)
	}
	if !h.multi() {
		xid(h.xmax)
		return must
	}
	multi := multixact.MultiXactId(h.xmax)
	if multi == multixact.InvalidMultiXactId {
		return must
	}
	seen.sawMulti(multi)
	must = must || multixact.Precedes(multi, f.cut.MultiXactCutoff)
	if f.mxs != nil {
		members, _ := f.mxs.Members(multi)
		for _, m := range members {
			xid(m.Xid)
		}
	}
	return must
}

// unfrozen gets the oldest ids of a page that is not frozen
// (lazy_scan_noprune).
func (f *freezer) unfrozen(page storage.Page) (left oldest, must bool, err error) {
	left = oldest{f.cut.OldestXmin, f.cut.OldestMxact}
	err = storage.EachNormalTuple(page, func(_ uint16, _ int, tup []byte) error {
		must = f.shouldFreeze(readHeader(tup), &left) || must
		return nil
	})
	return left, must, err
}

func (f *freezer) didCommit(xid storage.TransactionID, hinted bool) bool {
	return hinted || f.committed == nil || f.committed(xid)
}

// OldestIDs reads the oldest ids that a relation has, or limit and multiLimit if
// it has no older ones.
func OldestIDs(pool *storage.Pool, rel storage.RelFileNode, mxs *multixact.Store, limit storage.TransactionID, multiLimit multixact.MultiXactId) (storage.TransactionID, multixact.MultiXactId, error) {
	f := freezer{cut: Cutoffs{OldestXmin: limit, OldestMxact: multiLimit, FreezeLimit: limit, MultiXactCutoff: multiLimit}, mxs: mxs}
	all := oldest{limit, multiLimit}
	n, err := pool.NBlocks(rel)
	for blk := storage.BlockNumber(0); blk < n && err == nil; blk++ {
		var slot *storage.Slot
		if slot, err = pool.Pin(storage.BufferTag{Rel: rel, Block: blk}); err != nil {
			break
		}
		slot.RLock()
		if !storage.IsNew(slot.Page()) {
			var ids oldest
			ids, _, err = f.unfrozen(slot.Page())
			all.merge(ids)
		}
		slot.RUnlock()
		pool.Unpin(slot)
	}
	return all.xid, all.multi, err
}
