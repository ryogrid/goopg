package xlog

// subxact.go — subtransactions in the reorder buffer
// (ReorderBufferAssignChild / ReorderBufferCommitChild / subtransaction
// abort, reorderbuffer.c). M0149-0064.
//
// A change made inside a SAVEPOINT carries the subtransaction's xid. PG
// queues it under the subtransaction's top-level transaction as soon as the
// parent is known: under wal_level = logical the first record of every
// subtransaction names its top-level xid (XLR_BLOCK_ID_TOPLEVEL_XID →
// ReorderBufferAssignChild), so a streamed transaction streams its
// subtransactions' changes too, in WAL order, each tagged with its own xid.
// At commit the record's subxact list folds any child not yet assigned
// into the transaction (ReorderBufferCommitChild); the abort record of a
// rolled-back subtransaction drops its changes and, when the transaction
// was already streamed, sends a stream abort naming the subxid.
//
// goopg's WAL does not write the TOPLEVEL_XID block; the walsender hands
// the decoder a resolver over the subtransaction map (SetTopLevelResolver)
// instead (ledgered). A record that does carry the block is honoured.

import (
	"fmt"
	"sort"

	"github.com/goopg/goopg/internal/storage"
)

// SetTopLevelResolver installs fn, which maps a subtransaction xid to its
// top-level xid (the xid itself when it is not a known subtransaction).
func (d *Decoder) SetTopLevelResolver(fn func(storage.TransactionID) storage.TransactionID) {
	d.topLevelOf = fn
}

// AssignChild records that sub's changes belong to top
// (ReorderBufferAssignChild, from a record's XLR_BLOCK_ID_TOPLEVEL_XID).
// Changes sub already queued as a transaction of its own move to top.
func (d *Decoder) AssignChild(top, sub storage.TransactionID) {
	if top == storage.InvalidTransactionID || sub == storage.InvalidTransactionID || top == sub {
		return
	}
	if d.parentOf == nil {
		d.parentOf = map[storage.TransactionID]storage.TransactionID{}
	}
	d.parentOf[sub] = top
	d.buf.mergeChild(top, sub)
}

// topLevel is the transaction xid's changes are queued under.
func (d *Decoder) topLevel(xid storage.TransactionID) storage.TransactionID {
	if top, ok := d.parentOf[xid]; ok {
		return top
	}
	if d.topLevelOf != nil {
		if top := d.topLevelOf(xid); top != storage.InvalidTransactionID {
			return top
		}
	}
	return xid
}

// commitChildren folds top's committed subtransactions still queued on
// their own into top before it commits (ReorderBufferCommitChild).
func (d *Decoder) commitChildren(top storage.TransactionID, subxacts []storage.TransactionID) {
	for _, sub := range subxacts {
		if sub != top {
			d.buf.mergeChild(top, sub)
		}
		delete(d.parentOf, sub)
	}
}

// abortSubxact drops the changes of top's rolled-back subtransaction sub
// and of its children; a transaction part of which was streamed gets a
// stream abort naming sub, so the subscriber discards them too
// (ReorderBufferAbort on a subtransaction → stream_abort_cb).
func (d *Decoder) abortSubxact(top, sub storage.TransactionID, children []storage.TransactionID, abortLSN uint64) error {
	drop := map[storage.TransactionID]bool{sub: true}
	for _, c := range children {
		drop[c] = true
	}
	for x := range drop {
		d.buf.Abort(x) // a child still queued on its own
		delete(d.parentOf, x)
	}
	t, ok := d.buf.txns[top]
	if !ok {
		return nil
	}
	kept := t.changes[:0]
	for _, c := range t.changes {
		if c.SubXID != 0 && drop[c.SubXID] {
			sz := changeSize(c)
			t.size -= sz
			d.buf.size -= sz
			continue
		}
		kept = append(kept, c)
	}
	for i := len(kept); i < len(t.changes); i++ {
		t.changes[i] = Change{}
	}
	t.changes = kept
	if !t.streamed {
		return nil
	}
	sp, ok := d.plugin.(StreamingPlugin)
	if !ok {
		return nil
	}
	d.at(abortLSN)
	if err := sp.StreamAbort(top, sub, abortLSN); err != nil {
		return fmt.Errorf("wal: decoder StreamAbort(xid=%d, subxid=%d): %w", top, sub, err)
	}
	return nil
}

// mergeChild moves sub's queued changes into top, keeping WAL order, each
// tagged with sub's xid.
func (rb *ReorderBuffer) mergeChild(top, sub storage.TransactionID) {
	st, ok := rb.txns[sub]
	if !ok {
		return
	}
	delete(rb.txns, sub)
	for i := range st.changes {
		if st.changes[i].SubXID == 0 {
			st.changes[i].SubXID = sub
		}
	}
	tt, ok := rb.txns[top]
	if !ok {
		st.xid = top
		rb.txns[top] = st
		return
	}
	tt.changes = append(tt.changes, st.changes...)
	sort.SliceStable(tt.changes, func(i, j int) bool { return tt.changes[i].LSN < tt.changes[j].LSN })
	tt.size += st.size
	tt.mergeToast(st.toast)
	if st.beginLSN != 0 && (tt.beginLSN == 0 || st.beginLSN < tt.beginLSN) {
		tt.beginLSN = st.beginLSN
	}
	if st.restartLSN != 0 && (tt.restartLSN == 0 || st.restartLSN < tt.restartLSN) {
		tt.restartLSN = st.restartLSN
	}
	tt.streamed = tt.streamed || st.streamed
}
