package executor

import (
	"encoding/binary"
	"errors"
	"hash/maphash"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// Unique checks and index inserts as one step.
//
// PG's _bt_doinsert checks a unique key and inserts its entry under one lock
// on the leaf page, so of two transactions inserting the same key the second
// always sees the first. goopg checks before it writes the heap row and
// inserts the entry after that. Two sessions could both pass the check and then
// both insert. M0149-0124.
//
// Every entry of a unique index is therefore inserted under the lock of its
// key's stripe, and each insert advances the stripe's counter. A check notes
// the counter before it looks at the index. If the counter is the same when the
// entry is inserted, nobody has inserted that key since, and the check still
// holds. Otherwise it is repeated.

type uniqueStripe struct {
	mu  sync.Mutex
	gen atomic.Uint64
	_   [48]byte // one cache line each
}

var (
	uniqueStripes  [1024]uniqueStripe
	uniqueHashSeed = maphash.MakeSeed()
)

// uniqueProbe is one index's passed check, waiting for the row's entry.
type uniqueProbe struct {
	idxOID uint32
	stripe *uniqueStripe
	gen    uint64
	// check repeats the check: it waits for a transaction that holds the key
	// and returns the violation.
	check func() error
	// free reports, without waiting, that nobody holds the key.
	free func() bool
	// own is set to the row's place in the heap for a check that searches the
	// heap and so finds the row itself.
	own *storage.ItemPointer
}

// uniqueStripeOf is the stripe of key in idx. Equal keys always have the same
// stripe; when equal values can have different bytes, or the entry holds more
// than the key, the whole index uses one.
func uniqueStripeOf(ctx *Context, idx *catalog.Index, cols []catalog.Column, key []byte) *uniqueStripe {
	var h maphash.Hash
	h.SetSeed(uniqueHashSeed)
	var oid [4]byte
	binary.LittleEndian.PutUint32(oid[:], idx.OID)
	_, _ = h.Write(oid[:])
	if len(key) > 0 && uniqueKeyBytesDecide(idx, cols) {
		// A tuple key starts with the IndexTupleData header: the heap TID and
		// the size.
		if ctx.pgIndexKeyDesc(idx) != nil && len(key) > 8 {
			key = key[8:]
		}
		_, _ = h.Write(key)
	}
	return &uniqueStripes[h.Sum64()%uint64(len(uniqueStripes))]
}

// uniqueKeyBytesDecide reports that two keys of idx are equal exactly when
// their bytes are.
func uniqueKeyBytesDecide(idx *catalog.Index, cols []catalog.Column) bool {
	if len(idx.IncludeColumns) > 0 || idx.NullsNotDistinct {
		return false
	}
	for _, c := range idx.ColCollations {
		if c != "" {
			return false // possibly nondeterministic
		}
	}
	for _, name := range idx.Columns {
		p := -1
		if name != "" {
			p = columnPosition(cols, name)
		}
		if p < 0 || cols[p].Type.IsArray {
			return false
		}
		switch cols[p].Type.Name {
		case "int2", "int4", "int8", "smallint", "integer", "int", "bigint", "oid", "bool", "boolean",
			"date", "timestamp", "timestamptz", "uuid", "bytea":
		case "text", "varchar", "bpchar", "name":
			if cols[p].Collation != "" {
				return false // possibly nondeterministic
			}
		case "numeric", "decimal":
			if len(cols[p].Type.Args) == 0 {
				return false // 1.0 = 1.00
			}
		default:
			return false
		}
	}
	return true
}

// beginUniqueProbe notes the stripe's counter. Call it before the check.
func beginUniqueProbe(ctx *Context, idx *catalog.Index, cols []catalog.Column, key []byte) uniqueProbe {
	st := uniqueStripeOf(ctx, idx, cols, key)
	return uniqueProbe{idxOID: idx.OID, stripe: st, gen: st.gen.Load()}
}

// keepUniqueProbe stores a passed check of row until its entry is inserted.
func keepUniqueProbe(ctx *Context, row Row, p uniqueProbe) {
	if len(row) == 0 {
		return
	}
	if ctx.uniqueProbeRow != &row[0] {
		ctx.uniqueProbes, ctx.uniqueProbeRow = ctx.uniqueProbes[:0], &row[0]
	}
	for i := range ctx.uniqueProbes {
		if ctx.uniqueProbes[i].idxOID == p.idxOID {
			ctx.uniqueProbes[i] = p
			return
		}
	}
	ctx.uniqueProbes = append(ctx.uniqueProbes, p)
}

// takeUniqueProbe returns and forgets idx's passed check of row, or nil: the
// index is not unique, its check is deferred, or the row's key did not change.
func takeUniqueProbe(ctx *Context, row Row, idx *catalog.Index) *uniqueProbe {
	if len(row) == 0 || ctx.uniqueProbeRow != &row[0] {
		return nil
	}
	for i := range ctx.uniqueProbes {
		if p := ctx.uniqueProbes[i]; p.idxOID == idx.OID && p.stripe != nil {
			ctx.uniqueProbes[i].stripe = nil
			return &p
		}
	}
	return nil
}

// dropUniqueProbes forgets the checks of the row before, so a row that reuses
// its slice does not inherit them.
func dropUniqueProbes(ctx *Context) {
	ctx.uniqueProbes, ctx.uniqueProbeRow = ctx.uniqueProbes[:0], nil
	ctx.exprKeys = ctx.exprKeys[:0]
}

// exprKey is the key that a unique check computed for the row at row. The entry
// is made of the same: FormIndexDatum runs once for both, and an expression can
// be volatile, wait for a lock or print a message.
type exprKey struct {
	idxOID uint32
	row    *Datum
	key    []byte
	vals   []Datum // in the tuple format: those of the expressions
}

func keepExprKey(ctx *Context, row Row, idx *catalog.Index, key []byte) {
	if len(row) > 0 {
		ctx.exprKeys = append(ctx.exprKeys, exprKey{idx.OID, &row[0], key, nil})
	}
}

func keepExprValues(ctx *Context, row Row, idx *catalog.Index, vals []Datum) {
	if len(row) > 0 {
		ctx.exprKeys = append(ctx.exprKeys, exprKey{idx.OID, &row[0], nil, vals})
	}
}

// takeExprKey returns and forgets the key of row in idx.
func takeExprKey(ctx *Context, row Row, idx *catalog.Index) ([]byte, bool) {
	k, ok := takeExpr(ctx, row, idx)
	return k.key, ok
}

func takeExpr(ctx *Context, row Row, idx *catalog.Index) (exprKey, bool) {
	for i, k := range ctx.exprKeys {
		if k.idxOID == idx.OID && len(row) > 0 && k.row == &row[0] {
			ctx.exprKeys = append(ctx.exprKeys[:i], ctx.exprKeys[i+1:]...)
			return k, true
		}
	}
	return exprKey{}, false
}

// checkedExprValue is the value of expression key i of row that its check had.
func checkedExprValue(ctx *Context, row Row, idx *catalog.Index, i int) (Datum, bool) {
	for _, k := range ctx.exprKeys {
		if k.idxOID == idx.OID && len(row) > 0 && k.row == &row[0] && i < len(k.vals) {
			return k.vals[i], true
		}
	}
	return Datum{}, false
}

// insertUnique runs insert, which files an entry in a unique index, in one step
// with the check p. st is the key's stripe.
func insertUnique(st *uniqueStripe, p *uniqueProbe, insert func() error) error {
	for try := 0; ; try++ {
		st.mu.Lock()
		// After a few lost races the check runs under the lock, so that an index
		// with one stripe cannot starve an insert.
		if p == nil || st.gen.Load() == p.gen || try > 2 && p.free() {
			err := insert()
			st.gen.Add(1)
			st.mu.Unlock()
			return err
		}
		st.mu.Unlock()
		p.gen = st.gen.Load()
		if err := p.check(); err != nil {
			return err
		}
	}
}

// noteKeyHolder remembers the open transaction, if any, that inserted or is
// deleting a tuple a check counted as a conflict.
func noteKeyHolder(ctx *Context, h storage.HeapTupleHeader) {
	if openForeignXID(ctx, h.Xmin) {
		ctx.uniqueHolder = h.Xmin
	} else if xmax := openForeignDeleter(ctx, h); xmax != storage.InvalidTransactionID {
		ctx.uniqueHolder = xmax
	}
}

// noteExclusionHolder is noteKeyHolder for the check of an exclusion constraint, at the
// tuple ptr of rel.
func noteExclusionHolder(ctx *Context, h storage.HeapTupleHeader, ptr storage.ItemPointer, rel storage.RelFileNode) {
	if noteKeyHolder(ctx, h); ctx.uniqueHolder != storage.InvalidTransactionID {
		ctx.exclusionWait = &lockWait{waitRecheckExclusion, ptr, rel}
	}
}

// openForeignXID reports that xid is another transaction that is still open.
func openForeignXID(ctx *Context, xid storage.TransactionID) bool {
	return ctx.TxnMgr != nil && xid != storage.InvalidTransactionID && !xidIsSelf(ctx, xid) && ctx.TxnMgr.IsXIDActive(xid)
}

// openForeignDeleter is the other open transaction that deletes or updates the
// tuple, or InvalidTransactionID.
func openForeignDeleter(ctx *Context, h storage.HeapTupleHeader) storage.TransactionID {
	xmax := h.Xmax
	if xmax == storage.InvalidTransactionID || storage.IsHeapTupleLockOnly(h.Infomask) {
		return storage.InvalidTransactionID
	}
	if storage.IsHeapTupleXmaxMulti(h.Infomask) {
		xmax = multixactUpdaterXID(ctx.MultiXact, xmax)
	}
	if !openForeignXID(ctx, xmax) {
		return storage.InvalidTransactionID
	}
	return xmax
}

// waitForKeyHolders runs check until its result does not depend on an open
// transaction: it waits for that one to end and checks again
// (_bt_check_unique's xwait, check_exclusion_or_unique_constraint). Two
// transactions that wait for each other are a deadlock.
func waitForKeyHolders(ctx *Context, check func() error) error {
	for {
		ctx.uniqueHolder, ctx.exclusionWait = storage.InvalidTransactionID, nil
		err := check()
		holder := ctx.uniqueHolder
		if err == nil || holder == storage.InvalidTransactionID {
			return err
		}
		if werr := waitForXact(ctx, holder, ctx.exclusionWait); werr != nil {
			return werr
		}
	}
}

// isUniqueViolation reports a duplicate key, or a conflict with an EXCLUDE
// constraint.
func isUniqueViolation(err error) bool {
	var ee *ExecError
	return errors.As(err, &ee) && (ee.Code == "23505" || ee.Code == "23P01")
}

// insertUniqueEntry is insertUnique for a btree entry.
func insertUniqueEntry(ctx *Context, idx *catalog.Index, cols []catalog.Column, p *uniqueProbe, tree *nbtree.BTree, key []byte, ptr storage.ItemPointer) error {
	insert := func() error { return tree.Insert(key, ptr) }
	if !idx.Unique && !idx.Primary && !idx.IsExclusion {
		return insert()
	}
	st := uniqueStripeOf(ctx, idx, cols, key)
	if p != nil {
		st = p.stripe
	}
	return insertUnique(st, p, insert)
}
