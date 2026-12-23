// WAL → Decoder classifier for the M0008 logical-decoding
// pipeline. Walks records (typically through a *RecordIterator)
// and dispatches them into a *Decoder by xid.
//
// Per-record xid extraction:
//
//   - HeapInsert: xmin parsed from the encoded heap-tuple bytes
//     (the on-disk tuple header carries xmin at offset 0).
//     This is the inserting xact.
//   - HeapHotUpdate / HeapUpdate: xmin parsed from the new-tuple
//     bytes — the updating xact stamps xmin on the new tuple
//     (the same xact also stamps xmax on the old slot).
//   - HeapDelete: the encoded record carries xmax — the xact
//     that stamped the tuple as deleted.
//   - XactCommit / XactAbort: xid in the payload.
//   - HeapVacuum / BtreeInsert / BtreeSplit / PageImage /
//     Checkpoint: skipped — not user-data transactional events.
//
// See docs/design/0008-0001-logical-decoding-pipeline.md.
package xlog

import (
	"encoding/binary"

	"github.com/goopg/goopg/internal/storage"
)

// Classify dispatches a single WAL record into the decoder.
// Records that aren't user-data transactional events (vacuum,
// btree, page image, checkpoint) are silently skipped — the
// decoder doesn't care about them and the apply worker won't
// see them.
//
// Returns the first error from the decoder's plugin path; the
// caller (typically a long-lived classifier loop) decides
// whether to disconnect the slot or keep going.
func Classify(d *Decoder, r Record) error {
	if d == nil {
		return nil
	}
	if err := classify(d, r); err != nil {
		return err
	}
	// A stream callback run from ApplyChange / ApplyAbort. M0149-0063a.
	return d.takeStreamErr()
}

func classify(d *Decoder, r Record) error {
	if len(r.Payload) == 0 {
		// PG-format records (a block ref is present, so parseXLogRecordData
		// leaves Payload nil) dispatch on the decoded XLog header. HeapInsert is
		// the first record flipped to PG form (A2); other PG-format records
		// (checkpoint, FPI, …) are not user-data changes and skip.
		return classifyDecodedXLog(d, r)
	}
	switch r.Payload[0] {
	case RecordKindHeapInsert:
		rel, blk, slot, tuple, err := DecodeHeapInsert(r.Payload)
		if err != nil {
			return err
		}
		xid, ok := xminFromTuple(tuple)
		if !ok {
			// Truncated tuple body: nothing useful for the
			// decoder. Don't fail the whole stream — log via
			// the no-op return; recovery already validated
			// the record's CRC, so this would be an internal
			// invariant break, not corruption.
			return nil
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeInsert,
			LSN:      r.EndLSN,
			Rel:      rel,
			Block:    blk,
			LineSlot: slot,
			NewTuple: tuple,
		})
		return nil
	case RecordKindHeapHotUpdate:
		rel, blk, oldSlot, _, tuple, err := DecodeHeapHotUpdate(r.Payload)
		if err != nil {
			return err
		}
		// The updating xact's xid lives at offset 0 of the
		// new tuple body (xmin). xmax in the record header is
		// the same value, but xminFromTuple keeps the extract
		// path identical to HeapInsert above.
		xid, ok := xminFromTuple(tuple)
		if !ok {
			return nil
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeUpdate,
			LSN:      r.EndLSN,
			Rel:      rel,
			Block:    blk,
			LineSlot: oldSlot,
			NewTuple: tuple,
			// OldTuple intentionally empty — HOT-update
			// records do not carry the pre-image. Under
			// REPLICA IDENTITY DEFAULT, pgoutput's
			// writeUpdate emits 'U' relOid 'N' newTuple
			// directly (no K/O block), matching upstream's
			// logicalrep_write_update.
		})
		return nil
	case RecordKindHeapUpdate:
		p, err := DecodeHeapUpdate(r.Payload)
		if err != nil {
			return err
		}
		xid, ok := xminFromTuple(p.Tuple)
		if !ok {
			return nil
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeUpdate,
			LSN:      r.EndLSN,
			Rel:      p.Rel,
			Block:    p.NewBlk,
			LineSlot: p.NewLineSlot,
			NewTuple: p.Tuple,
		})
		return nil
	case RecordKindHeapDelete:
		rel, blk, slot, xmax, oldTuple, err := DecodeHeapDelete(r.Payload)
		if err != nil {
			return err
		}
		if xmax == storage.InvalidTransactionID {
			return nil
		}
		d.ApplyChange(xmax, Change{
			Kind:     ChangeDelete,
			LSN:      r.EndLSN,
			Rel:      rel,
			Block:    blk,
			LineSlot: slot,
			OldTuple: oldTuple, // nil for legacy records without the extension
			// FULL replica identity / pre-delete tuple
		})
		return nil
	case RecordKindXactCommit:
		xid, err := DecodeXactMarker(r.Payload)
		if err != nil {
			return err
		}
		return d.ApplyCommitAt(xid, r.StartLSN, r.EndLSN)
	case RecordKindXactAbort:
		xid, err := DecodeXactMarker(r.Payload)
		if err != nil {
			return err
		}
		d.ApplyAbort(xid)
		return nil
	}
	// Other kinds (HeapVacuum, BtreeInsert, BtreeSplit,
	// PageImage, Checkpoint) aren't user-data transactional
	// events — skip silently so the decoder loop stays simple.
	return nil
}

// classifyDecodedXLog dispatches a PG-format record (no native Payload) into the
// decoder using its decoded XLog header + block refs. Currently only heap-insert
// is flipped to PG form; the inserting xid is the record header's xl_xid (== the
// tuple's t_xmin), and the tuple is reconstructed from block 0 exactly as
// recovery does. Other rmgrs / opcodes are not user-data changes and skip.
func classifyDecodedXLog(d *Decoder, r Record) error {
	if r.XLog == nil {
		return nil
	}
	h := r.XLog.Header
	if r.XLog.TopLevelXID != 0 {
		// The first record of a subtransaction names its top-level xid
		// (DecodeXLogRecord's XLR_BLOCK_ID_TOPLEVEL_XID →
		// ReorderBufferAssignChild). M0149-0064.
		d.AssignChild(storage.TransactionID(r.XLog.TopLevelXID), storage.TransactionID(h.XID))
	}
	if h.Rmid == RmgrXact {
		// A6: PG xl_xact_commit / xl_xact_abort carry the xid in the header
		// (xl_xid) and no block ref. Drive the reorder buffer by xact boundary.
		switch h.Info & xlogXactOpMask {
		case xlogXactCommit:
			// The committed subtransactions' changes commit with it
			// (DecodeCommit → ReorderBufferCommitChild). M0149-0064.
			p, err := ParseXactRecord(h.Info, r.XLog.MainData)
			if err != nil {
				return err
			}
			return d.ApplyCommitSubxactsAt(storage.TransactionID(h.XID), xidList(p.Subxacts), r.StartLSN, r.EndLSN, r.XLog.RecordOrigin)
		case xlogXactAbort:
			// xl_xid is a subtransaction for ROLLBACK TO SAVEPOINT's
			// record; its subxacts are the children aborted with it.
			p, err := ParseXactRecord(h.Info, r.XLog.MainData)
			if err != nil {
				return err
			}
			return d.ApplyAbortSubxactsAt(storage.TransactionID(h.XID), xidList(p.Subxacts), r.EndLSN)
		case xlogXactPrepare:
			// DecodePrepare: with two-phase decoding the transaction goes
			// out here (twophase_decode.go); otherwise it decodes nothing
			// until it is finished. M0149-0068a.
			st, err := ParseTwoPhaseState(r.XLog.MainData)
			if err != nil {
				if !d.twoPhase {
					return nil // the PREPARE decodes nothing without two-phase
				}
				return err
			}
			xid := storage.TransactionID(h.XID)
			if st.XID != 0 {
				xid = st.XID
			}
			return d.ApplyPrepareAt(xid, st.Subxacts, st.GID, r.StartLSN, r.EndLSN, st.PreparedAt)
		case xlogXactCommitPrepared, xlogXactAbortPrepared:
			// Without two-phase decoding, a prepared transaction is decoded
			// when it is finished (DecodeCommit / DecodeAbort with the
			// xl_xact_twophase xid). M0149-0015a. With it, the finish is a
			// commit_prepared / rollback_prepared. M0149-0068a.
			p, err := ParseXactRecord(h.Info, r.XLog.MainData)
			if err != nil {
				return err
			}
			xactTime := xactRecordTime(r.XLog.MainData)
			if h.Info&xlogXactOpMask == xlogXactCommitPrepared {
				return d.ApplyCommitPreparedAt(storage.TransactionID(p.TwophaseXid), xidList(p.Subxacts), r.StartLSN, r.EndLSN, xactTime)
			}
			return d.ApplyRollbackPreparedAt(storage.TransactionID(p.TwophaseXid), xidList(p.Subxacts), r.EndLSN, xactTime)
		}
		return nil
	}
	if h.Rmid == RmgrLogicalMessage && h.Info&XLRRmgrInfoMask == xlogLogicalMessage {
		m, err := DecodeLogicalMessage(r.XLog.MainData)
		if err != nil {
			return err
		}
		return d.applyLogicalMessage(storage.TransactionID(h.XID), r.EndLSN, m)
	}
	if h.Rmid == RmgrHeap2 && h.Info&xlogHeapOpMask == xlogHeap2MultiInsert {
		return d.applyMultiInsert(r)
	}
	if h.Rmid != RmgrHeap {
		return nil
	}
	if h.Info&xlogHeapOpMask == xlogHeapTruncate {
		// No block reference: the relids are in the main data.
		t, err := DecodeHeapTruncate(r.XLog.MainData)
		if err != nil {
			return err
		}
		d.applyHeapTruncate(storage.TransactionID(h.XID), r.EndLSN, t)
		return nil
	}
	block, ok := xlogBlockRefByID(r.XLog, 0)
	if !ok {
		return nil
	}
	switch h.Info & xlogHeapOpMask {
	case xlogHeapInsert:
		offnum, err := decodeXLogHeapInsertMainData(r.XLog.MainData)
		if err != nil {
			return err
		}
		// DecodeInsert: an insert without XLH_INSERT_CONTAINS_NEW_TUPLE
		// (HEAP_INSERT_NO_LOGICAL — a table rewrite) is not a change.
		// M0149-0061l.
		if xlogHeapInsertFlags(r.XLog.MainData)&xlhInsertContainsNewTuple == 0 {
			d.noteTransaction(storage.TransactionID(h.XID), r.EndLSN)
			return nil
		}
		xid := storage.TransactionID(h.XID)
		tuple, err := decodeXLogHeapInsertTuple(block, xid, offnum)
		if err != nil {
			return err
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeInsert,
			LSN:      r.EndLSN,
			Rel:      block.Rel,
			Block:    block.Block,
			LineSlot: offnum,
			NewTuple: tuple,
		})
	case xlogHeapDelete:
		_, offnum, _, flags, err := decodeXLogHeapDeleteMainData(r.XLog.MainData)
		if err != nil {
			return err
		}
		// The xmax can be a MultiXactId; DecodeDelete takes the record's xid too.
		xid := storage.TransactionID(r.XLog.Header.XID)
		if xid == storage.InvalidTransactionID {
			return nil
		}
		if flags&xlhDeleteIsSuper != 0 {
			// INSERT ... ON CONFLICT takes back the row that it had put in to
			// see whether there is a conflict: nothing has happened.
			d.buf.dropInsert(d.topLevel(xid), block.Rel, block.Block, offnum)
			return nil
		}
		var oldTuple []byte
		if flags&(xlhDeleteContainsOldTuple|xlhDeleteContainsOldKey) != 0 && len(r.XLog.MainData) > sizeOfXLogHeapDeleteData {
			oldTuple, err = reconstructMarshaledTupleFromHeader(r.XLog.MainData[sizeOfXLogHeapDeleteData:])
			if err != nil {
				return err
			}
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeDelete,
			LSN:      r.EndLSN,
			Rel:      block.Rel,
			Block:    block.Block,
			LineSlot: offnum,
			OldTuple: oldTuple,
		})
	case xlogHeapHotUpdate, xlogHeapUpdate:
		_, oldOffnum, _, flags, _, newOffnum, err := decodeXLogHeapUpdateMainData(r.XLog.MainData)
		if err != nil {
			return err
		}
		// DecodeUpdate: a record without the new tuple (its page image took
		// the tuple's place) was not logically logged.
		if flags&xlhUpdateContainsNewTuple == 0 {
			d.noteTransaction(storage.TransactionID(h.XID), r.EndLSN)
			return nil
		}
		xid := storage.TransactionID(h.XID)
		tuple, err := decodeXLogHeapInsertTuple(block, xid, newOffnum)
		if err != nil {
			return err
		}
		// DecodeUpdate: XLH_UPDATE_CONTAINS_OLD (REPLICA IDENTITY FULL, or a
		// changed key) puts the old tuple after xl_heap_update in main data.
		// Without it — DEFAULT identity, key unchanged — OldTuple stays
		// empty and the subscriber keys the row by the new tuple.
		var oldTuple []byte
		if flags&(xlhUpdateContainsOldTuple|xlhUpdateContainsOldKey) != 0 && len(r.XLog.MainData) > sizeOfXLogHeapUpdateData {
			oldTuple, err = reconstructMarshaledTupleFromHeader(r.XLog.MainData[sizeOfXLogHeapUpdateData:])
			if err != nil {
				return err
			}
		}
		d.ApplyChange(xid, Change{
			Kind:     ChangeUpdate,
			LSN:      r.EndLSN,
			Rel:      block.Rel,
			Block:    block.Block,
			LineSlot: oldOffnum,
			NewTuple: tuple,
			OldTuple: oldTuple,
		})
	}
	return nil
}

// applyMultiInsert is DecodeMultiInsert: PostgreSQL's COPY has the rows of a page
// in one record.
func (d *Decoder) applyMultiInsert(r Record) error {
	xid := storage.TransactionID(r.XLog.Header.XID)
	block, ok := xlogBlockRefByID(r.XLog, 0)
	if !ok {
		return nil
	}
	flags, offsets, err := decodeXLogHeapMultiInsertMainData(r.XLog.MainData, r.XLog.Header.Info&xlogHeapInit != 0)
	if err != nil {
		return err
	}
	if flags&xlhInsertContainsNewTuple == 0 {
		d.noteTransaction(xid, r.EndLSN)
		return nil
	}
	tuples, err := decodeXLogMultiInsertTuples(block.Data, len(offsets))
	if err != nil {
		return err
	}
	for i, offnum := range offsets {
		d.ApplyChange(xid, Change{
			Kind:     ChangeInsert,
			LSN:      r.EndLSN,
			Rel:      block.Rel,
			Block:    block.Block,
			LineSlot: offnum,
			NewTuple: buildTupleFromXLogHeapHeader(tuples[i].header, tuples[i].data, xid, block.Block, offnum),
		})
	}
	return nil
}

// xminFromTuple parses the xmin field at offset 0 of an encoded
// heap-tuple body. Returns ok=false when the payload is shorter
// than the tuple header (defensive — recovery already validates
// CRC, but a mis-shaped record shouldn't crash the decoder).
func xminFromTuple(tuple []byte) (storage.TransactionID, bool) {
	if len(tuple) < 4 {
		return 0, false
	}
	// Heap tuple bytes start with xmin(4) — see
	// internal/storage/heap.go MarshalBinary. This lets us
	// extract the xact id without re-parsing the whole header.
	return storage.TransactionID(uint32FromLE(tuple[0:4])), true
}

func uint32FromLE(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// xidList converts a record's raw xid array.
func xidList(in []uint32) []storage.TransactionID {
	if len(in) == 0 {
		return nil
	}
	out := make([]storage.TransactionID, len(in))
	for i, x := range in {
		out[i] = storage.TransactionID(x)
	}
	return out
}

// xactRecordTime is an xl_xact_commit / xl_xact_abort record's xact_time,
// its first field (TimestampTz).
func xactRecordTime(mainData []byte) int64 {
	if len(mainData) < 8 {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(mainData[:8]))
}
