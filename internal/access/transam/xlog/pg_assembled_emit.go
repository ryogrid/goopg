package xlog

import (
	"encoding/binary"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// pg_assembled_emit.go carries PG-format records (built by assembleXLogRecord)
// through the existing payload-based Append machinery WITHOUT the native
// wrapXLogMainData single-chunk wrapping.
//
// The whole emit path (Writer.Append → tryAppend / append / appendPGCompat →
// encodeRecordXLog + predictXLogRecordLen) is keyed on a []byte payload. A
// native record is a goopg RecordKind body that encodeRecordXLog wraps as one
// main-data chunk and classifies via payload[0] (classifyXLogRecord). A
// PG-format record's body is already fully assembled (block refs + FPI +
// main-data chunk, via assembleXLogRecord) and must be emitted verbatim under an
// explicit (xl_rmid, xl_info, xl_xid) header — never re-wrapped or re-classified.
//
// To reuse the concurrency-sensitive append/reservation machinery unchanged, a
// PG-format record is passed as a thin ENVELOPE: a reserved marker byte, the
// header fields (rmid, info, xid), then the assembled body. encodeRecordXLog and
// predictXLogRecordLen recognise the marker and emit the body directly. The
// envelope is a PRE-ENCODE TRANSPORT only — it is stripped before the record is
// framed, so it never appears in the on-disk WAL stream (unlike the removed
// canonical / native-skip tags). This is the "emit PG records at the source,
// never convert" path (docs/design/wal-pg-identical-stream/01-record-content-parity.md):
// the body is built once at the mutation site, not translated from a native record.

// pgAssembledMarker tags an Append payload as a pre-assembled PG record.
// 0xFF is reserved: goopg RecordKind values are dense only up to ~132, leaving
// 133..255 free. TestPGAssembledMarkerReserved guards the reservation against a
// future RecordKind colliding with it.
const pgAssembledMarker byte = 0xFF

// pgAssembledEnvelopeHeader = marker(1) + rmid(1) + info(1) + xid(4).
const pgAssembledEnvelopeHeader = 7

// framePGAssembled wraps an assembled PG record body (from assembleXLogRecord)
// in the transport envelope consumed by encodeRecordXLog / predictXLogRecordLen.
func framePGAssembled(rmid Rmgr, info uint8, xid uint32, body []byte) []byte {
	out := make([]byte, pgAssembledEnvelopeHeader+len(body))
	out[0] = pgAssembledMarker
	out[1] = byte(rmid)
	out[2] = info
	binary.LittleEndian.PutUint32(out[3:7], xid)
	copy(out[pgAssembledEnvelopeHeader:], body)
	return out
}

// framedAssemble assembles a PG record and frames it in ONE allocation: the
// envelope header is handed to the assembler as a prefix instead of being
// prepended by a second copy afterwards. review/260831 XL-21.
func framedAssemble(rmid Rmgr, info uint8, xid uint32, mainData []byte, blocks []BlockRef) ([]byte, error) {
	var env [pgAssembledEnvelopeHeader]byte
	env[0] = pgAssembledMarker
	env[1] = byte(rmid)
	env[2] = info
	binary.LittleEndian.PutUint32(env[3:7], xid)
	return assembleXLogRecordInto(env[:], mainData, blocks)
}

// unframePGAssembled reports whether payload is a pre-assembled PG envelope and,
// if so, returns its header fields and the assembled body (aliasing payload).
func unframePGAssembled(payload []byte) (rmid Rmgr, info uint8, xid uint32, body []byte, ok bool) {
	if len(payload) < pgAssembledEnvelopeHeader || payload[0] != pgAssembledMarker {
		return 0, 0, 0, nil, false
	}
	rmid = Rmgr(payload[1])
	info = payload[2]
	xid = binary.LittleEndian.Uint32(payload[3:7])
	body = payload[pgAssembledEnvelopeHeader:]
	return rmid, info, xid, body, true
}

// encodeAssembledXLog frames an already-assembled PG record body into the
// on-disk XLogRecord stream: the 24-byte header carrying (rmid, info, xid, prev)
// + the body + trailing MAXALIGN pad. It is the non-wrapping counterpart of
// encodeRecordXLog and shares its prev / CRC / pad conventions. Returns the
// padded stream and the un-padded record length (== xl_tot_len).
func encodeAssembledXLog(body []byte, rmid Rmgr, info uint8, xid uint32, prev uint64) ([]byte, int, error) {
	realLen := xlogRecordHeaderSize + len(body)
	header := XLogRecord{
		TotLen: uint32(realLen),
		XID:    xid,
		Prev:   prev,
		Info:   info,
		Rmid:   rmid,
	}
	out := make([]byte, maxAlignXLog(realLen))
	if err := EncodeXLogRecordHeader(out[:xlogRecordHeaderSize], header, body); err != nil {
		return nil, 0, fmt.Errorf("wal: encode assembled xlog header: %w", err)
	}
	copy(out[xlogRecordHeaderSize:realLen], body)
	return out, realLen, nil
}

// xlhInsertContainsNewTuple is PG's XLH_INSERT_CONTAINS_NEW_TUPLE
// (heapam_xlog.h): block 0 carries the inserted tuple's data.
const xlhInsertContainsNewTuple uint8 = 0x08

// EncodeHeapInsertPG builds a PostgreSQL xl_heap_insert record for one heap
// tuple insertion, framed for the assembled-record Append path
// (framePGAssembled). It is the PG-format replacement for the goopg-native
// EncodeHeapInsert. `tuple` is the fully marshaled HeapTuple
// (storage.HeapTuple.MarshalBinary): a fixed 23-byte header, then the null
// bitmap + alignment + column data. The record carries:
//   - main data: xl_heap_insert{offnum uint16 = lineSlot, flags uint8}
//   - block 0 (HAS_DATA): xl_heap_header{t_infomask2, t_infomask, t_hoff} + the
//     tuple bytes past the fixed header (tuple[SizeOfHeapTupleHeaderData:]),
//     verbatim (bitmap + padding + data).
//
// The owning xid is the tuple's xmin (tuple[0:4]) and is stamped into the
// XLogRecord header (xl_xid); replay reconstructs the fixed header from it and
// self-points t_ctid at (blk, lineSlot) — which A2-pre made the primary store
// too, so stored page == replay.
//
// initPage marks this as the FIRST tuple on a freshly-initialised page: the info
// byte gets XLOG_HEAP_INIT_PAGE (0x80) and block 0 is REGBUF_WILL_INIT. This is
// mandatory for heterogeneous PG-standby replay — PG's heap redo then PageInit's
// the (possibly not-yet-extended) page before applying the tuple, instead of
// treating a missing page as a "reference to an invalid page" and PANICking. It
// matches PG's own first-insert-on-a-new-page behaviour. goopg's own replay
// masks the opcode with xlogHeapOpMask (0x70), so the 0x80 flag is ignored there
// and the tuple still applies to the smgr-create-extended page.
func EncodeHeapInsertPG(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, tuple []byte, initPage bool) ([]byte, error) {
	return EncodeHeapInsertPGVis(rel, blk, lineSlot, tuple, initPage, false)
}

// EncodeHeapInsertPGVis is EncodeHeapInsertPG for an insert that cleared the
// page's visibility-map bits: visCleared sets XLH_INSERT_ALL_VISIBLE_CLEARED,
// as heap_insert does when PageIsAllVisible held (heapam.c), and redo clears
// the bits too.
//
// images holds the page when the record must carry it (withFullPageImage); so
// for the other encoders here, by block reference.
func EncodeHeapInsertPGVis(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, tuple []byte, initPage, visCleared bool, images ...storage.Page) ([]byte, error) {
	if len(tuple) < storage.SizeOfHeapTupleHeaderData {
		return nil, fmt.Errorf("wal: heap-insert tuple %d bytes < fixed header %d", len(tuple), storage.SizeOfHeapTupleHeaderData)
	}
	xid := binary.LittleEndian.Uint32(tuple[0:4]) // t_xmin

	// xl_heap_header (sizeOfXLogHeapHeaderData=5): t_infomask2, t_infomask,
	// t_hoff — the tuple's fixed-header offsets [18:20]/[20:22]/[22] — then the
	// tuple bytes past the fixed header, verbatim.
	blockData := make([]byte, 0, sizeOfXLogHeapHeaderData+len(tuple)-storage.SizeOfHeapTupleHeaderData)
	blockData = append(blockData, tuple[18:22]...)  // t_infomask2 (2) + t_infomask (2)
	blockData = append(blockData, tuple[22])        // t_hoff
	blockData = append(blockData, tuple[storage.SizeOfHeapTupleHeaderData:]...)

	mainData := make([]byte, sizeOfXLogHeapInsertData)
	binary.LittleEndian.PutUint16(mainData[0:2], lineSlot) // offnum
	// XLH_INSERT_CONTAINS_NEW_TUPLE unless the insert is
	// HEAP_INSERT_NO_LOGICAL (an in-place rewrite, no_logical_insert.go).
	block := BlockRef{ID: 0, Rel: rel, Block: blk, Data: blockData, WillInit: initPage}
	logical := !InsertIsNoLogical(rel, storage.TransactionID(xid))
	if attachTupleImage(&block, images, logical) && logical {
		mainData[2] = xlhInsertContainsNewTuple // flags
	}
	if visCleared {
		mainData[2] |= xlogHeapInsertAllVisibleCleared
	}

	info := xlogHeapInsert
	if initPage {
		info |= xlogHeapInit
	}
	return framedAssemble(RmgrHeap, info, xid, mainData, []BlockRef{block})
}

// logicallyLogged is RelationIsLogicallyLogged for the relation file rel:
// wal_level is logical and it is not a system catalog.
func logicallyLogged(rel storage.RelFileNode) bool {
	return logicalWAL.Load() && rel.RelOid >= firstNormalObjectID
}

// attachTupleImage attaches the page image of a record whose block 0 holds a
// new heap tuple, and reports whether the tuple is still in the record. As
// heap_insert and log_heap_update do (REGBUF_KEEP_DATA), an image replaces the
// tuple unless logical decoding will read it.
func attachTupleImage(b *BlockRef, images []storage.Page, logical bool) bool {
	if len(images) == 0 || images[0] == nil {
		return true
	}
	b.Image = &FullPageImage{Page: images[0], Apply: true}
	if logical && logicallyLogged(b.Rel) {
		return true
	}
	b.Data = nil
	return false
}

// sizeOfXLogHeapDeleteData is PG's SizeOfHeapDelete: xmax(4) + offnum(2) +
// infobits_set(1) + flags(1).
const sizeOfXLogHeapDeleteData = 8

// xlhDeleteContainsOldTuple is PG's XLH_DELETE_CONTAINS_OLD_TUPLE
// (heapam_xlog.h): main data carries the pre-delete tuple after xl_heap_delete.
const xlhDeleteContainsOldTuple uint8 = 0x02

// xlhDeleteContainsOldKey is XLH_DELETE_CONTAINS_OLD_KEY: only the replica
// identity is in it. goopg always writes the whole tuple.
const xlhDeleteContainsOldKey uint8 = 0x04

// xlhDeleteIsSuper / xlhDeleteIsPartitionMove are PG's XLH_DELETE_IS_SUPER and
// XLH_DELETE_IS_PARTITION_MOVE (heapam_xlog.h:105-106). goopg emits neither —
// its upsert path locks before inserting rather than speculating, and it has no
// partitioning — but replay honours both, because a hosted PG's WAL carries
// them (M0131-S21h).
const (
	xlhDeleteIsSuper         uint8 = 0x08
	xlhDeleteIsPartitionMove uint8 = 0x10
)

// EncodeHeapDeletePG builds a PostgreSQL xl_heap_delete record for one heap
// deletion (an xmax stamp on the deleted tuple), framed for the assembled-record
// Append path. Main data is xl_heap_delete{xmax, offnum, infobits_set, flags};
// block 0 references the tuple's page (no block data). When oldTuple is non-nil
// (logical replication needs the pre-delete row), the old tuple is appended to
// main data as xl_heap_header{t_infomask2, t_infomask, t_hoff} + the tuple bytes
// past the fixed header, and XLH_DELETE_CONTAINS_OLD_TUPLE is set — mirroring
// PG's log_heap_delete.
//
// infobits_set is 0: goopg stamps a plain deleter xmax (no HEAP_KEYS_UPDATED, no
// lock bits), and replay reproduces it with PageSetHeapTupleXmax, matching the
// native replay. xl_xid = xmax (the deleting xact).
func EncodeHeapDeletePG(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, xmax storage.TransactionID, oldTuple []byte) ([]byte, error) {
	return EncodeHeapDeletePGVis(rel, blk, lineSlot, storage.TupleXmax{Xid: xmax, Xmax: xmax}, oldTuple, false)
}

// EncodeHeapDeletePGVis is EncodeHeapDeletePG for a delete that cleared the
// page's visibility-map bits (XLH_DELETE_ALL_VISIBLE_CLEARED, heap_delete).
func EncodeHeapDeletePGVis(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, xmax storage.TupleXmax, oldTuple []byte, visCleared bool, images ...storage.Page) ([]byte, error) {
	mainData := make([]byte, sizeOfXLogHeapDeleteData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(xmax.Xmax))
	binary.LittleEndian.PutUint16(mainData[4:6], lineSlot)
	mainData[6] = computeInfobits(xmax.Infomask, xmax.Infomask2)

	var flags uint8
	if visCleared {
		flags |= xlhDeleteAllVisibleCleared
	}
	if len(oldTuple) >= storage.SizeOfHeapTupleHeaderData {
		flags |= xlhDeleteContainsOldTuple
		mainData = append(mainData, oldTuple[18:22]...) // t_infomask2 + t_infomask
		mainData = append(mainData, oldTuple[22])       // t_hoff
		mainData = append(mainData, oldTuple[storage.SizeOfHeapTupleHeaderData:]...)
	}
	mainData[7] = flags

	return framedAssemble(RmgrHeap, xlogHeapDelete, uint32(xmax.Xid), mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk}}, images))
}

// EncodeHeapLockPG builds the xl_heap_lock record of a row lock (heapam.c,
// heap_lock_tuple): main data {xmax, offnum, infobits_set, flags}, block 0 the
// tuple's page.
func EncodeHeapLockPG(rel storage.RelFileNode, blk storage.BlockNumber, lineSlot uint16, xmax storage.TupleXmax, frozenCleared bool, images ...storage.Page) ([]byte, error) {
	mainData := make([]byte, sizeOfXLogHeapLockData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(xmax.Xmax))
	binary.LittleEndian.PutUint16(mainData[4:6], lineSlot)
	mainData[6] = computeInfobits(xmax.Infomask, xmax.Infomask2)
	if frozenCleared {
		mainData[7] = xlhLockAllFrozenCleared
	}
	return framedAssemble(RmgrHeap, xlogHeapLock, uint32(xmax.Xid), mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk}}, images))
}

// EncodeMultiXactPG frames a record of the multixact package.
func EncodeMultiXactPG(info uint8, data []byte) ([]byte, error) {
	return framedAssemble(RmgrMultiXact, info, 0, data, nil)
}

// computeInfobits is compute_infobits: the xmax bits of a tuple header as the
// heap lock, update and delete records carry them.
func computeInfobits(infomask, infomask2 uint16) uint8 {
	var bits uint8
	if infomask&storage.HeapXmaxIsMulti != 0 {
		bits |= xlhlXmaxIsMulti
	}
	if infomask&storage.HeapXmaxLockOnly != 0 {
		bits |= xlhlXmaxLockOnly
	}
	if infomask&storage.HeapXmaxExclLock != 0 {
		bits |= xlhlXmaxExclLock
	}
	if infomask&storage.HeapXmaxKeyShrLock != 0 {
		bits |= xlhlXmaxKeyShrLock
	}
	if infomask2&storage.HeapKeysUpdated != 0 {
		bits |= xlhlKeysUpdated
	}
	return bits
}

// heapHeaderPlusData splits a marshaled HeapTuple into the block-0 payload PG
// carries for insert/update: xl_heap_header (t_infomask2, t_infomask, t_hoff)
// followed by the tuple bytes past the fixed 23-byte header (null bitmap +
// padding + column data), verbatim.
func heapHeaderPlusData(tuple []byte) []byte {
	out := make([]byte, 0, sizeOfXLogHeapHeaderData+len(tuple)-storage.SizeOfHeapTupleHeaderData)
	out = append(out, tuple[18:22]...) // t_infomask2 (2) + t_infomask (2)
	out = append(out, tuple[22])       // t_hoff
	out = append(out, tuple[storage.SizeOfHeapTupleHeaderData:]...)
	return out
}

// sizeOfXLogHeapUpdateData is PG's SizeOfHeapUpdate: old_xmax(4) + old_offnum(2)
// + old_infobits_set(1) + flags(1) + new_xmax(4) + new_offnum(2).
const sizeOfXLogHeapUpdateData = 14

// xlhUpdateContainsNewTuple is PG's XLH_UPDATE_CONTAINS_NEW_TUPLE (heapam_xlog.h):
// block 0 carries the new tuple's data.
const xlhUpdateContainsNewTuple uint8 = 0x10

// xlhUpdatePrefixFromOld / xlhUpdateSuffixFromOld are PG's
// XLH_UPDATE_PREFIX_FROM_OLD / XLH_UPDATE_SUFFIX_FROM_OLD (heapam_xlog.h:91-92).
// log_heap_update strips the bytes the new tuple shares with the old one from
// the record and stores only the two lengths, so redo has to splice them back
// in from the old version (M0131-S21g). goopg never SETS them — its own emit is
// always the uncompressed form — but a real PG's stream is full of them.
const (
	xlhUpdatePrefixFromOld uint8 = 0x20
	xlhUpdateSuffixFromOld uint8 = 0x40
)

// EncodeHeapHotUpdatePG builds a PostgreSQL xl_heap_update record for one HOT
// (same-page) update, framed for the assembled-record Append path. Main data is
// xl_heap_update{old_xmax, old_offnum, old_infobits_set=0, flags=CONTAINS_NEW_TUPLE,
// new_xmax=0, new_offnum}; block 0 references the (shared) page and carries the
// new tuple as xl_heap_header + tuple bytes past the fixed header. The new tuple
// already carries HEAP_ONLY_TUPLE in its infomask. Prefix/suffix compression is
// skipped (PREFIX/SUFFIX_FROM_OLD unset). opcode = XLOG_HEAP_HOT_UPDATE (0x40);
// xl_xid = xmax (the updating xact).
//
// A HOT update touches only one page, so there is no block 1. Replay places the
// new tuple at new_offnum on block 0 and stamps the old tuple (old_offnum) with
// old_xmax + t_ctid->new + HEAP_HOT_UPDATED (replayDecodedXLogHeapUpdate).
func EncodeHeapHotUpdatePG(rel storage.RelFileNode, blk storage.BlockNumber, oldSlot, newSlot uint16, xmax storage.TransactionID, newTuple []byte) ([]byte, error) {
	return EncodeHeapHotUpdatePGVis(rel, blk, oldSlot, newSlot, xmax, newTuple, false)
}

// EncodeHeapHotUpdatePGVis is EncodeHeapHotUpdatePG for an update that
// cleared the (shared) page's visibility-map bits: heap_update sets
// XLH_UPDATE_OLD_ALL_VISIBLE_CLEARED for the old page, and a HOT update has
// no other page.
func EncodeHeapHotUpdatePGVis(rel storage.RelFileNode, blk storage.BlockNumber, oldSlot, newSlot uint16, xmax storage.TransactionID, newTuple []byte, visCleared bool) ([]byte, error) {
	return EncodeHeapHotUpdatePGOld(rel, blk, oldSlot, newSlot, storage.TupleXmax{Xid: xmax, Xmax: xmax}, newTuple, nil, visCleared)
}

// xlhUpdateContainsOldTuple is PG's XLH_UPDATE_CONTAINS_OLD_TUPLE
// (heapam_xlog.h): main data carries the old tuple after xl_heap_update.
const xlhUpdateContainsOldTuple uint8 = 0x04

// xlhUpdateContainsOldKey is PG's XLH_UPDATE_CONTAINS_OLD_KEY: the old
// tuple in main data holds only the replica identity key.
const xlhUpdateContainsOldKey uint8 = 0x08

// EncodeHeapHotUpdatePGOld is EncodeHeapHotUpdatePGVis carrying the old
// tuple for logical decoding: log_heap_update appends ExtractReplicaIdentity's
// old tuple to main data (xl_heap_header + the tuple bytes past the fixed
// header) and sets XLH_UPDATE_CONTAINS_OLD_TUPLE when the relation's replica
// identity is FULL at wal_level = logical. oldTuple nil omits it.
func EncodeHeapHotUpdatePGOld(rel storage.RelFileNode, blk storage.BlockNumber, oldSlot, newSlot uint16, xmax storage.TupleXmax, newTuple, oldTuple []byte, visCleared bool, images ...storage.Page) ([]byte, error) {
	if len(newTuple) < storage.SizeOfHeapTupleHeaderData {
		return nil, fmt.Errorf("wal: heap-hot-update new tuple %d bytes < fixed header %d", len(newTuple), storage.SizeOfHeapTupleHeaderData)
	}
	mainData := make([]byte, sizeOfXLogHeapUpdateData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(xmax.Xmax)) // old_xmax
	binary.LittleEndian.PutUint16(mainData[4:6], oldSlot)           // old_offnum
	mainData[6] = computeInfobits(xmax.Infomask, xmax.Infomask2)    // old_infobits_set
	block := BlockRef{ID: 0, Rel: rel, Block: blk, Data: heapHeaderPlusData(newTuple)}
	if attachTupleImage(&block, images, true) {
		mainData[7] = xlhUpdateContainsNewTuple // flags
	}
	if visCleared {
		mainData[7] |= xlhUpdateOldAllVisibleCleared
	}
	copy(mainData[8:12], newTuple[4:8])                     // new_xmax: lockers of the old version
	binary.LittleEndian.PutUint16(mainData[12:14], newSlot) // new_offnum
	if len(oldTuple) >= storage.SizeOfHeapTupleHeaderData {
		mainData[7] |= xlhUpdateContainsOldTuple
		mainData = append(mainData, heapHeaderPlusData(oldTuple)...)
	}

	return framedAssemble(RmgrHeap, xlogHeapHotUpdate, uint32(xmax.Xid), mainData, []BlockRef{block})
}

// EncodeHeapUpdatePG builds a PostgreSQL xl_heap_update record for one NON-HOT
// heap update (XLOG_HEAP_UPDATE, 0x20) — B0.2's catalog-ALTER record (doc 02a
// §3), shared with any future non-HOT user-table flip. Layout mirrors upstream
// log_heap_update (heapam.c): main data is the same 14-byte xl_heap_update as
// the HOT form; block 0 is the NEW tuple's page carrying xl_heap_header +
// tuple bytes; when the old version lives on a DIFFERENT page, block 1
// references it (no data). Same-page updates carry a single block 0, exactly
// like PG. Prefix/suffix compression is not used. xl_xid = xmax (the updating
// xact); replay stamps the old tuple WITHOUT HOT bits (the successor is
// reached via indexes) and places the new version at new_offnum.
func EncodeHeapUpdatePG(rel storage.RelFileNode, oldBlk storage.BlockNumber, oldSlot uint16,
	newBlk storage.BlockNumber, newSlot uint16, xmax storage.TransactionID, newTuple []byte) ([]byte, error) {
	return EncodeHeapUpdatePGVis(rel, oldBlk, oldSlot, newBlk, newSlot, xmax, newTuple, false, false, false)
}

// EncodeHeapUpdatePGVis is EncodeHeapUpdatePG for an update that cleared
// visibility-map bits: oldCleared sets XLH_UPDATE_OLD_ALL_VISIBLE_CLEARED
// (the old version's page), newCleared XLH_UPDATE_NEW_ALL_VISIBLE_CLEARED
// (the new version's page, only when it is another page), as heap_update
// does. initPage says that the new version is the only tuple of its page
// (XLOG_HEAP_INIT_PAGE), which redo then makes instead of reading it.
func EncodeHeapUpdatePGVis(rel storage.RelFileNode, oldBlk storage.BlockNumber, oldSlot uint16,
	newBlk storage.BlockNumber, newSlot uint16, xmax storage.TransactionID, newTuple []byte, oldCleared, newCleared, initPage bool, images ...storage.Page) ([]byte, error) {
	if len(newTuple) < storage.SizeOfHeapTupleHeaderData {
		return nil, fmt.Errorf("wal: heap-update new tuple %d bytes < fixed header %d", len(newTuple), storage.SizeOfHeapTupleHeaderData)
	}
	mainData := make([]byte, sizeOfXLogHeapUpdateData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(xmax)) // old_xmax
	binary.LittleEndian.PutUint16(mainData[4:6], oldSlot)      // old_offnum
	mainData[6] = 0                                            // old_infobits_set
	blocks := []BlockRef{{ID: 0, Rel: rel, Block: newBlk, Data: heapHeaderPlusData(newTuple), WillInit: initPage}}
	if attachTupleImage(&blocks[0], images, true) {
		mainData[7] = xlhUpdateContainsNewTuple // flags
	}
	if oldCleared {
		mainData[7] |= xlhUpdateOldAllVisibleCleared
	}
	if newCleared && newBlk != oldBlk {
		mainData[7] |= xlhUpdateNewAllVisibleCleared
	}
	// new_xmax [8:12] stays 0 (the new tuple is not deleted).
	binary.LittleEndian.PutUint16(mainData[12:14], newSlot) // new_offnum
	if oldBlk != newBlk {
		old := BlockRef{ID: 1, Rel: rel, Block: oldBlk}
		if len(images) > 1 && images[1] != nil {
			old.Image = &FullPageImage{Page: images[1], Apply: true}
		}
		blocks = append(blocks, old)
	}
	info := xlogHeapUpdate
	if initPage {
		info |= xlogHeapInit
	}
	return framedAssemble(RmgrHeap, info, uint32(xmax), mainData, blocks)
}

// EncodeBtreeInsertUpperPG builds the xl_btree_insert record PG writes for an
// insertion into an INTERNAL page (XLOG_BTREE_INSERT_UPPER, _bt_insertonpg):
// main data xl_btree_insert{offnum}; block 0 the parent with the new downlink
// tuple as block data; block 1 the child whose split this downlink finishes,
// registered bare — redo clears its BTP_INCOMPLETE_SPLIT flag
// (btree_xlog_insert's _bt_clear_incomplete_split, nbtxlog.c). Same relation,
// so block 1 carries BKPBLOCK_SAME_REL, as XLogRecordAssemble sets it.
func EncodeBtreeInsertUpperPG(rel storage.RelFileNode, blk storage.BlockNumber, offnum uint16, item []byte, childBlk storage.BlockNumber, images ...storage.Page) ([]byte, error) {
	if len(item) == 0 {
		return nil, fmt.Errorf("wal: btree-insert-upper item is empty")
	}
	mainData := make([]byte, sizeOfXLogBtreeInsertData)
	binary.LittleEndian.PutUint16(mainData[0:2], offnum)
	return framedAssemble(RmgrBtree, xlogBtreeInsertUpper, 0, mainData, withFullPageImage([]BlockRef{
		{ID: 0, Rel: rel, Block: blk, Data: item},
		{ID: 1, Rel: rel, Block: childBlk, SameRel: true},
	}, images))
}

// sizeOfXLogBtreeInsertData is PG's SizeOfBtreeInsert: offnum(2).
const sizeOfXLogBtreeInsertData = 2

// EncodeBtreeInsertPG builds a PostgreSQL xl_btree_insert record for one leaf
// index-tuple insertion (XLOG_BTREE_INSERT_LEAF), framed for the assembled path.
// Main data is xl_btree_insert{offnum}; block 0 carries the new IndexTuple as
// block data. `offnum` is the physical 1-based offset number the writer placed
// the tuple at, which both a real-PG standby and goopg replay
// (btree.ApplyInsertRecordAt) apply at. It used to be a hard-coded 0 — a
// documented parity gap — because goopg replay re-inserted the tuple by key;
// M0130-S11.4 slice 3b-2c-ii-B2-b-ii made the offset real, since re-deriving
// the slot needs the index's comparison semantics and recovery has no catalog
// to resolve them from. xl_xid = 0 (btree index changes are not logical
// user-data events).
//
// If the item split the posting list before it, postingOff is where, and the record
// is XLOG_BTREE_INSERT_POST with postingOff before the item (_bt_insertonpg).
func EncodeBtreeInsertPG(rel storage.RelFileNode, blk storage.BlockNumber, offnum, postingOff uint16, item []byte, images ...storage.Page) ([]byte, error) {
	if len(item) == 0 {
		return nil, fmt.Errorf("wal: btree-insert item is empty")
	}
	mainData := make([]byte, sizeOfXLogBtreeInsertData)
	binary.LittleEndian.PutUint16(mainData[0:2], offnum)
	info := xlogBtreeInsertLeaf
	if postingOff != 0 {
		info = xlogBtreeInsertPost
		item = append(binary.LittleEndian.AppendUint16(nil, postingOff), item...)
	}
	return framedAssemble(RmgrBtree, info, 0, mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk, Data: item}}, images))
}

const (
	// xlogXactHasInfo is PG's XLOG_XACT_HAS_INFO — an xl_info bit above the
	// op-mask signalling that the xl_xact_commit/abort body carries an xinfo
	// word + xinfo-gated chunks after the fixed xact_time.
	xlogXactHasInfo uint8 = 0x80
	// xactXinfoHasInvals is PG's XACT_XINFO_HAS_INVALS (an xl_xact_xinfo bit):
	// the commit carries shared-invalidation messages (goopg uses it as the
	// relcache-init-file invalidation signal; the message array is empty).
	xactXinfoHasInvals uint32 = 1 << 3
	// minSizeOfXactCommit is PG's fixed xl_xact_commit prefix: xact_time (s8).
	minSizeOfXactCommit = 8
)

// EncodeXactCommitPG builds a PostgreSQL xl_xact_commit record, framed for the
// assembled path. The committing xid is carried in the record header (xl_xid),
// not the body. The body is xact_time (s8; 0 here — the production commit
// path stamps the commit time through EncodeXactCommitPGWithRelsAt). When hasInvals is set (the transaction changed a nailed catalog),
// XLOG_XACT_HAS_INFO + xinfo{HAS_INVALS} + an empty invals array (nmsgs=0) are
// appended, so standby replay unlinks the relcache init files (the old
// RecordKindXactCommitInval signal). No block references; opcode = XLOG_XACT_COMMIT.
func EncodeXactCommitPG(xid storage.TransactionID, hasInvals bool) ([]byte, error) {
	return EncodeXactCommitPGWithSubxacts(xid, nil, hasInvals)
}

// EncodeXactCommitPGWithSubxacts is EncodeXactCommitPG with an explicit
// subtransaction list (M0131-S22). When subxacts is non-empty the body gains
// XLOG_XACT_HAS_INFO + xinfo{HAS_SUBXACTS} + xl_xact_subxacts{nsubxacts,
// subxacts[]}, in the chunk order ParseCommitRecord walks (xact.c:5673-5732):
// xinfo, dbinfo, subxacts, …, invals. That is the shape a real PG writes for
// any transaction that used a SAVEPOINT, and the shape whose replay
// (ParseXactRecord + the initdb clog pass) stamps the whole transaction tree
// instead of only its top-level XID.
func EncodeXactCommitPGWithSubxacts(xid storage.TransactionID, subxacts []storage.TransactionID, hasInvals bool) ([]byte, error) {
	return EncodeXactCommitPGWithRels(xid, subxacts, nil, hasInvals)
}

// EncodeXactCommitPGWithRels is EncodeXactCommitPGWithSubxacts plus the
// relations the transaction dropped: a non-empty rels adds
// xinfo{HAS_RELFILELOCATORS} + xl_xact_relfilelocators{nrels, xlocators[]}
// after the subxacts chunk, as XactLogCommitRecord writes it
// (xact.c:5940-5946). Replay removes their files (xact_redo_commit →
// DropRelationFiles) and the WAL summarizer gives each fork limit block 0.
func EncodeXactCommitPGWithRels(xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode, hasInvals bool) ([]byte, error) {
	return EncodeXactCommitPGWithRelsAt(0, xid, subxacts, rels, hasInvals)
}

// TimestampTzNow is GetCurrentTimestamp: the current time as a TimestampTz,
// microseconds since 2000-01-01 00:00:00 UTC.
func TimestampTzNow() int64 {
	const pgEpochUnixMicros = 946684800 * 1000000
	return time.Now().UnixMicro() - pgEpochUnixMicros
}

// EncodeXactCommitPGWithRelsAt is EncodeXactCommitPGWithRels with the
// record's xact_time: XactLogCommitRecord stores the transaction's stop
// timestamp (GetCurrentTransactionStopTimestamp) there — what
// recovery_target_time, pg_waldump and a standby's
// pg_last_xact_replay_timestamp() read. The un-timed encoders write 0.
func EncodeXactCommitPGWithRelsAt(xactTime int64, xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode, hasInvals bool) ([]byte, error) {
	return EncodeXactCommitPGWithStatsAt(xactTime, xid, subxacts, rels, nil, hasInvals)
}

// EncodeXactCommitPGWithStatsAt is EncodeXactCommitPGWithRelsAt plus the
// cumulative-statistics entries of the objects the transaction dropped
// (pgstat_get_transactional_drops(true)): a non-empty stats adds
// xinfo{HAS_DROPPED_STATS} + xl_xact_stats_items{nitems, items[]} after the
// relfilelocators chunk and before the invals (xact.c:5948-5954). A standby
// replaying the commit drops those entries
// (xact_redo_commit → pgstat_execute_transactional_drops).
func EncodeXactCommitPGWithStatsAt(xactTime int64, xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode, stats []transam.XactStatsItem, hasInvals bool) ([]byte, error) {
	return EncodeXactCommitPGWithOriginAt(xactTime, xid, subxacts, rels, stats, hasInvals, transam.TxnOrigin{})
}

// XactOption adjusts a commit / abort record.
type XactOption uint8

// XactAELocks sets XACT_XINFO_HAS_AE_LOCKS: the transaction took (and
// logged, XLOG_STANDBY_LOCK) an AccessExclusiveLock, so a hot standby
// releases the replayed locks when it replays this record
// (StandbyReleaseLockTree; XactLogCommitRecord / XactLogAbortRecord set it
// from XACT_FLAGS_ACQUIREDACCESSEXCLUSIVELOCK). Without it the standby keeps
// the lock forever. M0149-0031a.
const XactAELocks XactOption = 1

// XactApplyFeedback sets XACT_COMPLETION_APPLY_FEEDBACK: the committer waits
// with synchronous_commit = remote_apply, so a standby reports its replay
// position as soon as it has replayed the record.
const XactApplyFeedback XactOption = 2

// xactCompletionApplyFeedback is XACT_COMPLETION_APPLY_FEEDBACK (xact.h).
const xactCompletionApplyFeedback = 1 << 29

// xactXinfoHasAELocks is XACT_XINFO_HAS_AE_LOCKS (xact.h).
const xactXinfoHasAELocks = 1 << 6

func xactOptsXinfo(opts []XactOption) uint32 {
	var x uint32
	for _, o := range opts {
		switch o {
		case XactAELocks:
			x |= xactXinfoHasAELocks
		case XactApplyFeedback:
			x |= xactCompletionApplyFeedback
		}
	}
	return x
}

// xactXinfoHasOrigin is XACT_XINFO_HAS_ORIGIN (xact.h).
const xactXinfoHasOrigin = 1 << 5

// EncodeXactCommitPGWithOriginAt is EncodeXactCommitPGWithStatsAt for a
// transaction applying changes from a replication origin
// (replorigin_session_origin != InvalidRepOriginId): XactLogCommitRecord
// adds xinfo HAS_ORIGIN + xl_xact_origin{origin_lsn, origin_timestamp}
// last, and the record header names the origin (XLOG_INCLUDE_ORIGIN), which
// logical decoding filters on (DecodeCommit → FilterByOrigin). A zero
// origin.ID writes the plain record. M0149-0062a.
func EncodeXactCommitPGWithOriginAt(xactTime int64, xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode, stats []transam.XactStatsItem, hasInvals bool, origin transam.TxnOrigin, opts ...XactOption) ([]byte, error) {
	info := xlogXactCommit
	xinfo := xactOptsXinfo(opts)
	if hasInvals {
		xinfo |= xactXinfoHasInvals
	}
	if len(subxacts) > 0 {
		xinfo |= xactXinfoHasSubxacts
	}
	if len(rels) > 0 {
		xinfo |= xactXinfoHasRelfilelocators
	}
	if len(stats) > 0 {
		xinfo |= xactXinfoHasDroppedStats
	}
	if origin.ID != 0 {
		xinfo |= xactXinfoHasOrigin
	}
	mainData := binary.LittleEndian.AppendUint64(nil, uint64(xactTime)) // xact_time
	if xinfo != 0 {
		info |= xlogXactHasInfo
		mainData = binary.LittleEndian.AppendUint32(mainData, xinfo)
	}
	mainData = appendXactSubxacts(mainData, subxacts)
	mainData = appendXactRelFileLocators(mainData, rels)
	mainData = appendXactStatsItems(mainData, stats)
	if hasInvals {
		// nmsgs = 0 (goopg carries no message array), matching upstream's
		// chunk order.
		mainData = binary.LittleEndian.AppendUint32(mainData, 0)
	}
	if origin.ID == 0 {
		return framedAssemble(RmgrXact, info, uint32(xid), mainData, nil)
	}
	// xl_xact_origin{origin_lsn XLogRecPtr, origin_timestamp TimestampTz}.
	mainData = binary.LittleEndian.AppendUint64(mainData, origin.LSN)
	mainData = binary.LittleEndian.AppendUint64(mainData, uint64(origin.Time))
	var env [pgAssembledEnvelopeHeader]byte
	env[0] = pgAssembledMarker
	env[1] = byte(RmgrXact)
	env[2] = info
	binary.LittleEndian.PutUint32(env[3:7], uint32(xid))
	return assembleXLogRecordOriginInto(env[:], mainData, nil, origin.ID)
}

// appendXactSubxacts appends xl_xact_subxacts{nsubxacts, subxacts[]} when
// subxacts is non-empty.
func appendXactSubxacts(mainData []byte, subxacts []storage.TransactionID) []byte {
	if len(subxacts) == 0 {
		return mainData
	}
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(int32(len(subxacts))))
	for _, sub := range subxacts {
		mainData = binary.LittleEndian.AppendUint32(mainData, uint32(sub))
	}
	return mainData
}

// appendXactStatsItems appends xl_xact_stats_items{nitems, items[]} when
// stats is non-empty. Each xl_xact_stats_item is {kind int, dboid Oid,
// objid_lo uint32, objid_hi uint32}.
func appendXactStatsItems(mainData []byte, stats []transam.XactStatsItem) []byte {
	if len(stats) == 0 {
		return mainData
	}
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(int32(len(stats))))
	for _, it := range stats {
		mainData = binary.LittleEndian.AppendUint32(mainData, uint32(it.Kind))
		mainData = binary.LittleEndian.AppendUint32(mainData, it.DBOid)
		mainData = binary.LittleEndian.AppendUint32(mainData, uint32(it.ObjID))
		mainData = binary.LittleEndian.AppendUint32(mainData, uint32(it.ObjID>>32))
	}
	return mainData
}

// appendXactRelFileLocators appends xl_xact_relfilelocators{nrels,
// xlocators[]} when rels is non-empty. The tablespace is mapped as
// EncodeSmgrCreatePG maps it: pg_global (1664) for a shared relation
// (DBOid 0), pg_default (1663) for goopg's TblOid 0.
func appendXactRelFileLocators(mainData []byte, rels []storage.RelFileNode) []byte {
	if len(rels) == 0 {
		return mainData
	}
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(int32(len(rels))))
	for _, r := range rels {
		spc := r.TblOid
		switch {
		case r.DBOid == 0:
			spc = pgGlobalTableSpaceOID
		case spc == 0:
			spc = storage.DatabaseTablespace(r.DBOid)
		}
		mainData = binary.LittleEndian.AppendUint32(mainData, spc)
		mainData = binary.LittleEndian.AppendUint32(mainData, storage.StorageDBOid(r.DBOid))
		mainData = binary.LittleEndian.AppendUint32(mainData, r.RelOid)
	}
	return mainData
}

// EncodeXactAbortPG builds a PostgreSQL xl_xact_abort record (xact_time 0 —
// the production path uses EncodeXactAbortPGWithRelsAt — no chunks). The aborting xid is carried in the header (xl_xid); opcode =
// XLOG_XACT_ABORT.
func EncodeXactAbortPG(xid storage.TransactionID) ([]byte, error) {
	return EncodeXactAbortPGWithSubxacts(xid, nil)
}

// EncodeXactAbortPGWithSubxacts is EncodeXactAbortPG with an explicit
// subtransaction list (M0131-S22). xl_xact_abort shares xl_xact_commit's chunk
// prefix and order (xact.h:334-345), so the encoding is the commit one minus
// the invals chunk aborts never carry.
func EncodeXactAbortPGWithSubxacts(xid storage.TransactionID, subxacts []storage.TransactionID) ([]byte, error) {
	return EncodeXactAbortPGWithRels(xid, subxacts, nil)
}

// EncodeXactAbortPGWithRels is EncodeXactAbortPGWithSubxacts plus the
// relations created by the aborting transaction, which its abort removes
// (XactLogAbortRecord's HAS_RELFILELOCATORS chunk, xact.c:6093-6099).
func EncodeXactAbortPGWithRels(xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode) ([]byte, error) {
	return EncodeXactAbortPGWithRelsAt(0, xid, subxacts, rels)
}

// EncodeXactAbortPGWithRelsAt is EncodeXactAbortPGWithRels with the record's
// xact_time (XactLogAbortRecord stores GetCurrentTransactionStopTimestamp).
func EncodeXactAbortPGWithRelsAt(xactTime int64, xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode) ([]byte, error) {
	return EncodeXactAbortPGWithStatsAt(xactTime, xid, subxacts, rels, nil)
}

// EncodeXactAbortPGWithStatsAt is EncodeXactAbortPGWithRelsAt plus the
// stats entries of the objects the aborting transaction created
// (pgstat_get_transactional_drops(false), XactLogAbortRecord's
// HAS_DROPPED_STATS chunk, xact.c:6101-6107).
func EncodeXactAbortPGWithStatsAt(xactTime int64, xid storage.TransactionID, subxacts []storage.TransactionID, rels []storage.RelFileNode, stats []transam.XactStatsItem, opts ...XactOption) ([]byte, error) {
	info := xlogXactAbort
	xinfo := xactOptsXinfo(opts)
	if len(subxacts) > 0 {
		xinfo |= xactXinfoHasSubxacts
	}
	if len(rels) > 0 {
		xinfo |= xactXinfoHasRelfilelocators
	}
	if len(stats) > 0 {
		xinfo |= xactXinfoHasDroppedStats
	}
	mainData := binary.LittleEndian.AppendUint64(nil, uint64(xactTime)) // xact_time
	if xinfo != 0 {
		info |= xlogXactHasInfo
		mainData = binary.LittleEndian.AppendUint32(mainData, xinfo)
	}
	mainData = appendXactSubxacts(mainData, subxacts)
	mainData = appendXactRelFileLocators(mainData, rels)
	mainData = appendXactStatsItems(mainData, stats)
	return framedAssemble(RmgrXact, info, uint32(xid), mainData, nil)
}

// EncodeXactAssignmentPG builds a PostgreSQL xl_xact_assignment record
// (XLOG_XACT_ASSIGNMENT, xact.h:218-223): the top-level XID a batch of
// subtransaction XIDs belongs to. goopg does not emit this on its own commit
// path — it rebuilds its subxact map from the native RecordKindXactAssignment
// marker — but a real PG tail is full of them (one per
// PGPROC_MAX_CACHED_SUBXIDS batch), and both replay passes must tolerate them:
// the physical pass as a page-level no-op, the initdb clog pass by NOT
// mistaking one for an abort (M0131-S22).
func EncodeXactAssignmentPG(xtop storage.TransactionID, subxacts []storage.TransactionID) ([]byte, error) {
	mainData := make([]byte, 0, 8+4*len(subxacts))
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(xtop))
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(int32(len(subxacts))))
	for _, sub := range subxacts {
		mainData = binary.LittleEndian.AppendUint32(mainData, uint32(sub))
	}
	body, err := assembleXLogRecord(mainData, nil)
	if err != nil {
		return nil, err
	}
	// xl_xid is the subtransaction currently assigning (PG logs the record from
	// the subxact's own context); the last of the batch stands in for it.
	recXID := xtop
	if len(subxacts) > 0 {
		recXID = subxacts[len(subxacts)-1]
	}
	return framePGAssembled(RmgrXact, xlogXactAssignment, uint32(recXID), body), nil
}

// xactCommitCarriesInvals reports whether a decoded xl_xact_commit body signals
// relcache invalidations (XLOG_XACT_HAS_INFO + xinfo HAS_INVALS).
func xactCommitCarriesInvals(info uint8, mainData []byte) bool {
	if info&xlogXactHasInfo == 0 || len(mainData) < minSizeOfXactCommit+4 {
		return false
	}
	xinfo := binary.LittleEndian.Uint32(mainData[minSizeOfXactCommit : minSizeOfXactCommit+4])
	return xinfo&xactXinfoHasInvals != 0
}

// xl_heap_prune flags (heapam_xlog.h XLHP_*), set in the record's second
// main-data byte and gating the block-0 sub-records in flag order.
const (
	// xlhpCleanupLock — XLHP_CLEANUP_LOCK (heapam_xlog.h:309). "The record was
	// produced while holding a cleanup lock", which upstream's redo reads as
	// permission to do a FULL prune: heap_xlog_prune_freeze takes the buffer
	// with a cleanup lock and passes `lp_truncate_only = (flags &
	// XLHP_CLEANUP_LOCK) == 0` to heap_page_prune_execute
	// (heapam_xlog.c:77,106). Without it, upstream asserts that every
	// now-unused slot was ALREADY LP_DEAD and carries no storage
	// (`Assert(ItemIdIsDead(lp) && !ItemIdHasStorage(lp))`, pruneheap.c:1677),
	// and separately that a no-cleanup-lock record carries no redirections and
	// no dead items at all (heapam_xlog.c:50).
	//
	// goopg's prune is a full one — it redirects HOT chain roots and reclaims
	// live-storage slots under the page's exclusive buffer lock — so the flag
	// is the honest description of it, and omitting it TRAPped a real PG
	// replaying a goopg crash tail (M0131-S27 discovery: assert-enabled 18.3
	// aborted the startup process at pruneheap.c:1677, taking the postmaster
	// with it; an assert-disabled build would instead have silently applied a
	// truncate-only prune to slots that still had storage).
	xlhpIsCatalogRel       uint8 = 1 << 1 // XLHP_IS_CATALOG_REL (snapshot conflicts invalidate logical slots)
	xlhpCleanupLock        uint8 = 1 << 2 // XLHP_CLEANUP_LOCK
	xlhpHasConflictHorizon uint8 = 1 << 3 // XLHP_HAS_CONFLICT_HORIZON (snapshot horizon in main data)
	xlhpHasFreezePlans     uint8 = 1 << 4 // XLHP_HAS_FREEZE_PLANS
	xlhpHasRedirections    uint8 = 1 << 5 // XLHP_HAS_REDIRECTIONS
	xlhpHasDeadItems       uint8 = 1 << 6 // XLHP_HAS_DEAD_ITEMS
	xlhpHasNowUnusedItems  uint8 = 1 << 7 // XLHP_HAS_NOW_UNUSED_ITEMS
)

// logicalWAL is XLogLogicalInfoActive(): wal_level is logical. goopg start
// sets it from the GUC (SetWALLevelLogical). M0149-0039a.
var logicalWAL atomic.Bool

// SetWALLevelLogical records whether the server runs at wal_level logical.
func SetWALLevelLogical(on bool) { logicalWAL.Store(on) }

// catalogRelForLogical is RelationIsAccessibleInLogicalDecoding for the
// relation a heap record touches: wal_level logical and a system catalog
// (or a catalog's TOAST table), i.e. a relfilenode below
// FirstNormalObjectId — goopg never rewrites a catalog, so its relfilenode is
// its OID. Its prune and visible records then carry XLHP_IS_CATALOG_REL /
// VISIBILITYMAP_XLOG_CATALOG_REL, which makes a standby's snapshot conflicts
// invalidate logical slots (ResolveRecoveryConflictWithSnapshot).
// A user table with user_catalog_table counts too (SetUserCatalogRelFunc,
// M0149-0039). M0149-0039a.
func catalogRelForLogical(rel storage.RelFileNode) bool {
	if !logicalWAL.Load() || rel.RelOid == 0 {
		return false
	}
	if rel.RelOid < firstNormalObjectID {
		return true
	}
	// RelationIsUsedAsCatalogTable: a user table with user_catalog_table.
	// M0149-0039.
	if fn := userCatalogRel.Load(); fn != nil {
		return (*fn)(rel)
	}
	return false
}

// userCatalogRel answers RelationIsUsedAsCatalogTable for a user relation's
// relfilenode; goopg start installs it over the catalog (SetUserCatalogRelFunc).
var userCatalogRel atomic.Pointer[func(storage.RelFileNode) bool]

// SetUserCatalogRelFunc installs the user_catalog_table lookup the heap
// emitters consult at wal_level logical. fn must not block. M0149-0039.
func SetUserCatalogRelFunc(fn func(storage.RelFileNode) bool) { userCatalogRel.Store(&fn) }

// sizeOfXLogHeapPruneData is PG's SizeOfHeapPrune: reason(1) + flags(1). A
// snapshot_conflict_horizon (u4) follows when XLHP_HAS_CONFLICT_HORIZON is set.
const sizeOfXLogHeapPruneData = 2

// EncodeHeapPruneOptPG builds a PostgreSQL xl_heap_prune record for one page
// prune (opportunistic or VACUUM-scan). Main data is {reason=0, flags}; block 0
// carries the redirection pairs (XLHP_HAS_REDIRECTIONS: ntargets + u2[2*n], each
// pair = old-slot, target-slot, matching goopg's [2]uint16 redirects exactly)
// then the now-dead slots (XLHP_HAS_DEAD_ITEMS: ntargets + u2[n]; items left
// LP_DEAD because an index entry still points at them, M0145-0008v), then the
// now-unused slots (XLHP_HAS_NOW_UNUSED_ITEMS: ntargets + u2[n]), in PG's
// sub-record order.
// opcode = XLOG_HEAP2_PRUNE_ON_ACCESS; xl_xid = 0 (pruning is not transactional
// user-data).
//
// horizon is the prune's snapshotConflictHorizon (latest_xid_removed); when
// valid the record sets XLHP_HAS_CONFLICT_HORIZON and carries it after the
// flags, as log_heap_prune_and_freeze does, so a hot standby resolves
// snapshot conflicts with it. M0149-0031a.
func EncodeHeapPruneOptPG(rel storage.RelFileNode, blk storage.BlockNumber, redirects [][2]uint16, dead, unused []uint16, horizon uint32, image ...storage.Page) ([]byte, error) {
	// XLHP_CLEANUP_LOCK unconditionally: goopg's prune redirects chain roots
	// and reclaims slots that still have storage, which is precisely the
	// full-prune shape upstream refuses to replay without this flag. See the
	// constant's comment (M0131-S27).
	flags := xlhpCleanupLock
	var blockData []byte
	if len(redirects) > 0 {
		flags |= xlhpHasRedirections
		blockData = binary.LittleEndian.AppendUint16(blockData, uint16(len(redirects)))
		for _, r := range redirects {
			blockData = binary.LittleEndian.AppendUint16(blockData, r[0])
			blockData = binary.LittleEndian.AppendUint16(blockData, r[1])
		}
	}
	if len(dead) > 0 {
		flags |= xlhpHasDeadItems
		blockData = binary.LittleEndian.AppendUint16(blockData, uint16(len(dead)))
		for _, d := range dead {
			blockData = binary.LittleEndian.AppendUint16(blockData, d)
		}
	}
	if len(unused) > 0 {
		flags |= xlhpHasNowUnusedItems
		blockData = binary.LittleEndian.AppendUint16(blockData, uint16(len(unused)))
		for _, u := range unused {
			blockData = binary.LittleEndian.AppendUint16(blockData, u)
		}
	}
	if horizon != 0 {
		flags |= xlhpHasConflictHorizon
	}
	if catalogRelForLogical(rel) {
		flags |= xlhpIsCatalogRel
	}
	mainData := []byte{0, flags} // reason = 0, flags
	if horizon != 0 {
		mainData = binary.LittleEndian.AppendUint32(mainData, horizon)
	}
	return framedAssemble(RmgrHeap2, xlogHeap2PruneOnAccess, 0, mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk, Data: blockData}}, image))
}

// EncodeHeapVacuumCleanupPG builds the xl_heap_prune record VACUUM's second
// heap pass writes (lazy_vacuum_heap_page, vacuumlazy.c): opcode
// XLOG_HEAP2_PRUNE_VACUUM_CLEANUP, reason PRUNE_VACUUM_CLEANUP, and only the
// now-unused sub-record, listing LP_DEAD items whose index entries are gone.
// No XLHP_CLEANUP_LOCK: no tuple byte moves, so PG's redo only marks the items
// unused and truncates the line-pointer array (heap_page_prune_execute's
// lp_truncate_only arm). M0145-0008v.
func EncodeHeapVacuumCleanupPG(rel storage.RelFileNode, blk storage.BlockNumber, unused []uint16, image ...storage.Page) ([]byte, error) {
	if len(unused) == 0 {
		return nil, fmt.Errorf("wal: heap vacuum-cleanup record needs at least one now-unused item")
	}
	blockData := binary.LittleEndian.AppendUint16(nil, uint16(len(unused)))
	for _, u := range unused {
		blockData = binary.LittleEndian.AppendUint16(blockData, u)
	}
	mainData := []byte{pruneReasonVacuumCleanup, xlhpHasNowUnusedItems}
	if catalogRelForLogical(rel) {
		mainData[1] |= xlhpIsCatalogRel
	}
	return framedAssemble(RmgrHeap2, xlogHeap2PruneVacuumClean, 0, mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk, Data: blockData}}, image))
}

// pruneReasonVacuumCleanup is PG's PRUNE_VACUUM_CLEANUP (PruneReason, heapam.h),
// the xl_heap_prune.reason of a second-heap-pass record.
const pruneReasonVacuumCleanup = 2

// EncodeHeapFreezePG builds a PostgreSQL xl_heap_prune record for one page's
// tuple freeze, with XLHP_HAS_FREEZE_PLANS and opcode
// XLOG_HEAP2_PRUNE_VACUUM_CLEANUP. page is the page AFTER goopg's freeze.
//
// A freeze plan is not a "freeze these" marker. heap_xlog_prune's redo
// (heap_execute_freeze_tuple) stores the plan's xmax, t_infomask2 and
// t_infomask into every listed tuple header. A plan with zeros therefore
// wipes the natts bits, and a PG server replaying it reads every column as
// NULL. heap_log_freeze_plan groups tuples whose new header fields are
// equal and sorts the plans (heap_log_freeze_cmp: xmax, infomask2,
// infomask, frzflags), with offsets ascending inside each plan. That is
// rebuilt here from the frozen tuples' own headers.
//
// M0149-0002.
func EncodeHeapFreezePG(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page, frozenSlots []uint16, image ...storage.Page) ([]byte, error) {
	if len(frozenSlots) == 0 {
		return nil, fmt.Errorf("wal: heap-freeze with no frozen slots")
	}
	type freezeKey struct {
		xmax                uint32
		infomask2, infomask uint16
	}
	type freezeTuple struct {
		key  freezeKey
		slot uint16
	}
	tuples := make([]freezeTuple, 0, len(frozenSlots))
	for _, slot := range frozenSlots {
		h, err := storage.PageGetItemRawNoCopy(page, slot)
		if err != nil || len(h) < storage.SizeOfHeapTupleHeaderData {
			return nil, fmt.Errorf("wal: heap-freeze slot %d has no tuple: %v", slot, err)
		}
		tuples = append(tuples, freezeTuple{
			key: freezeKey{
				xmax:      binary.LittleEndian.Uint32(h[4:8]),
				infomask2: binary.LittleEndian.Uint16(h[18:20]),
				infomask:  binary.LittleEndian.Uint16(h[20:22]),
			},
			slot: slot,
		})
	}
	sort.Slice(tuples, func(i, j int) bool {
		a, b := tuples[i].key, tuples[j].key
		switch {
		case a.xmax != b.xmax:
			return a.xmax < b.xmax
		case a.infomask2 != b.infomask2:
			return a.infomask2 < b.infomask2
		case a.infomask != b.infomask:
			return a.infomask < b.infomask
		}
		return tuples[i].slot < tuples[j].slot
	})
	var plans []freezeKey
	var counts []uint16
	for i, tp := range tuples {
		if i == 0 || tp.key != tuples[i-1].key {
			plans = append(plans, tp.key)
			counts = append(counts, 0)
		}
		counts[len(counts)-1]++
	}
	var blockData []byte
	blockData = binary.LittleEndian.AppendUint16(blockData, uint16(len(plans))) // nplans
	blockData = binary.LittleEndian.AppendUint16(blockData, 0)                  // pad2
	// Each xlhp_freeze_plan (sizeOfXLHPFreezePlan = 12): xmax, infomask2,
	// infomask, frzflags, the C struct's alignment pad byte, ntuples.
	for i, pl := range plans {
		blockData = binary.LittleEndian.AppendUint32(blockData, pl.xmax)
		blockData = binary.LittleEndian.AppendUint16(blockData, pl.infomask2)
		blockData = binary.LittleEndian.AppendUint16(blockData, pl.infomask)
		blockData = append(blockData, 0, 0) // frzflags, pad
		blockData = binary.LittleEndian.AppendUint16(blockData, counts[i])
	}
	// The trailing offset array, in plan order.
	for _, tp := range tuples {
		blockData = binary.LittleEndian.AppendUint16(blockData, tp.slot)
	}

	// XLHP_CLEANUP_LOCK for the same reason as the prune encoder above: this
	// record comes from VACUUM, which holds a cleanup lock on the page, and
	// upstream's redo derives its buffer-lock mode and its lp_truncate_only
	// decision from this bit alone (heapam_xlog.c:77,106).
	mainData := []byte{0, xlhpHasFreezePlans | xlhpCleanupLock} // reason = 0, flags
	if catalogRelForLogical(rel) {
		mainData[1] |= xlhpIsCatalogRel
	}
	return framedAssemble(RmgrHeap2, xlogHeap2PruneVacuumClean, 0, mainData, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk, Data: blockData}}, image))
}

// sizeOfXLogBtreeSplitData is PG's SizeOfBtreeSplit: level(4) + firstrightoff(2)
// + newitemoff(2) + postingoff(2). No tail padding — the uint32 leads.
const sizeOfXLogBtreeSplitData = 10

// EncodeBtreeSplitPG builds a PostgreSQL RM_BTREE split record
// (XLOG_BTREE_SPLIT_R opcode), shaped for upstream `btree_xlog_split`
// (nbtxlog.c:180-352). M0130-S11.5b replaced the previous image-only form,
// which carried NO main data at all: upstream's redo opens with an
// unconditional `XLogRecGetData` cast to `xl_btree_split` and reads
// `xlrec->level` before it looks at any block, so an FPI-only record is
// unreplayable by the engine it is shaped for — the images made goopg↔goopg
// replay work and nothing else.
//
//	main data: xl_btree_split{level, firstrightoff, newitemoff, postingoff}
//	block 0:   the left half — either the incremental form (the new item when it
//	           landed on this half, then the page's new high key) or a full-page
//	           image (see below)
//	block 1:   the new right sibling, WILL_INIT, block data = its item area in
//	           `_bt_restore_page` order — NO image
//	block 2:   the page that was the left page's right sibling, no data
//	           (non-rightmost split only; redo only patches its back-link)
//	block 3:   the child one level down whose incomplete-split flag this
//	           insertion finishes, no data (INTERNAL split only)
//
// Block 1 must be content, not an image: upstream's redo rebuilds the right
// page from scratch on every replay (`XLogInitBufferForRedo` + `_bt_pageinit` +
// `_bt_restore_page`) and would overwrite a restored image with whatever the
// block data says — an empty page if there were none. The right page's opaque
// header is not carried at all; redo derives it from the record's level and
// block tags, so this encoder REFUSES a right page whose header does not match
// `btree.SplitRightPageOpaque`, rather than logging a record whose redo builds
// a different page than the primary wrote.
//
// Block 0 as an image is upstream-legal, not a shortcut around it: PG's own
// `_bt_split` logs the left half incrementally (the new item plus the page's
// new high key) but its redo reaches that path only under `BLK_NEEDS_REDO` —
// with a backup image the left half takes `BLK_RESTORED` and the incremental
// rebuild, along with firstrightoff/newitemoff/postingoff, is skipped entirely.
// Upstream says as much in the comment above its own `XLogRegisterBufData`
// ("If XLogInsert decides that it can omit orignewitem due to logging a
// full-page image of the left page, everything still works out").
//
// M0130-S11.5b-2 makes the incremental form the DEFAULT, so a split record is
// two tuples rather than a page. It is not unconditional, because goopg's split
// is not upstream's: `splitPage` reads the whole page out, appends the new item,
// runs a DEDUP CONSOLIDATION pass over the merged list and refills both halves,
// so the left half can hold posting tuples that were never on the original page,
// can have lost the pre-split page's LP_DEAD-marked items, and (on a root split)
// still carries BTP_ROOT where upstream's `_bt_split` clears it. None of that is
// describable by three offsets.
//
// Rather than enumerate those cases here and hope the list stays complete, the
// encoder asks the pages: `btree.DescribeSplitLeft` derives the description from
// the pre-split page and the two halves, `btree.CheckSplitLeft` replays it and
// compares the result with the left half the primary actually wrote, and only a
// clean reproduction is logged incrementally. Anything else falls back to the
// image — the same CheckVacuumDelete discipline S11.5c introduced. A caller with
// no pre-split page or no new item (the pre-runtime/bulk paths) gets the image
// too.
//
// Under the image the three offsets are never read by any redo — upstream's or
// goopg's — but they are still filled in consistently rather than zeroed: the
// record is logged as SPLIT_R (new item on the right), firstrightoff is where
// the right half begins in the split page's offset numbering (P_FIRSTDATAKEY is
// 2 — the post-split left page is never rightmost, it links to the new right
// page), newitemoff equals it because the new item is the first right item under
// that description, and postingoff is 0 (no posting split). A reader that
// ignores the image and believes the main data therefore still gets a coherent
// story, just not the one the primary actually executed.
//
// postingoff is 0 in BOTH forms: goopg has no posting-list split at insert time
// (its dedup pass runs over the whole page instead), and a non-zero value would
// make redo run `_bt_swap_posting` over an item the primary never rewrote.
//
// Block 3 exists on an INTERNAL split only, and is MANDATORY there
// (M0130-S11.5b-3): an internal page is only ever inserted into to complete a
// split one level down, and upstream's redo clears that child's
// BTP_INCOMPLETE_SPLIT under `if (!isleaf) _bt_clear_incomplete_split(record,
// 3)` before it touches any other block. `XLogReadBufferForRedo` PANICs on an
// unregistered block id rather than reporting it, so a level > 0 record without
// block 3 does not merely lose the flag clear — it takes a real PG standby
// down. The encoder therefore refuses that combination, the same way
// EncodeBtreeNewRootPG refuses a level > 0 newroot with no block 1. A leaf
// split must NOT carry one: upstream has no cbuf there, and a block 3 its redo
// never reads would be a record PG cannot round-trip.
//
// The block carries no data because there is nothing to describe: the primary
// clears the flag itself (`splitPage`, mirroring _bt_split's own
// `cpageop->btpo_flags &= ~BTP_INCOMPLETE_SPLIT`) and redo re-derives the same
// mutation from the page it finds.
//
// xl_xid = 0 (index maintenance is not a logical user-data event).
func EncodeBtreeSplitPG(rel storage.RelFileNode, leftBlk, rightBlk storage.BlockNumber, prePage, leftPage, rightPage storage.Page, newItem []byte, sibBlk storage.BlockNumber, sibPage storage.Page, childBlk storage.BlockNumber, images ...storage.Page) ([]byte, error) {
	if len(leftPage) != storage.BlockSize || len(rightPage) != storage.BlockSize {
		return nil, fmt.Errorf("wal: btree-split left/right page must be %d bytes", storage.BlockSize)
	}
	level, err := nbtree.CheckSplitRightPageOpaque(rightPage, leftBlk, sibBlk)
	if err != nil {
		return nil, fmt.Errorf("wal: btree-split: %w", err)
	}
	rightData, err := nbtree.PGRestorePageData(rightPage)
	if err != nil {
		return nil, fmt.Errorf("wal: btree-split right items: %w", err)
	}

	leftData, err := nbtree.PGDataItemCount(leftPage)
	if err != nil {
		return nil, fmt.Errorf("wal: btree-split left item count: %w", err)
	}
	// P_FIRSTDATAKEY of the post-split left page: it links to the new right
	// page, so it is never rightmost and its first data item sits past P_HIKEY.
	firstRightOff := uint16(2 + leftData)
	newItemOff := firstRightOff
	info := xlogBtreeSplitR
	leftBlock := BlockRef{ID: 0, Rel: rel, Block: leftBlk, Image: &FullPageImage{Page: leftPage, Apply: true}}

	// The incremental left half, when the split the primary performed is one
	// upstream's record can describe AND replaying that description reproduces
	// the page it wrote.
	if desc, ok := nbtree.SplitLeftIsIncremental(prePage, leftPage, rightPage, newItem, level, rightBlk); ok {
		firstRightOff = desc.FirstRightOff
		newItemOff = desc.NewItemOff
		if desc.NewItemOnLeft {
			info = xlogBtreeSplitL
		}
		leftBlock = BlockRef{ID: 0, Rel: rel, Block: leftBlk, Data: nbtree.SplitLeftBlockData(desc)}
	}

	mainData := make([]byte, sizeOfXLogBtreeSplitData)
	binary.LittleEndian.PutUint32(mainData[0:4], level)
	binary.LittleEndian.PutUint16(mainData[4:6], firstRightOff)
	binary.LittleEndian.PutUint16(mainData[6:8], newItemOff)
	binary.LittleEndian.PutUint16(mainData[8:10], 0) // postingoff

	blocks := []BlockRef{
		leftBlock,
		{ID: 1, Rel: rel, Block: rightBlk, SameRel: true, WillInit: true, Data: rightData},
	}
	if sibBlk != storage.InvalidBlockNumber {
		if len(sibPage) != storage.BlockSize {
			return nil, fmt.Errorf("wal: btree-split sibling page must be %d bytes", storage.BlockSize)
		}
		blocks = append(blocks, BlockRef{ID: 2, Rel: rel, Block: sibBlk, SameRel: true})
	}
	if level > 0 {
		if childBlk == storage.InvalidBlockNumber {
			return nil, fmt.Errorf("wal: btree-split at level %d has no child block", level)
		}
		blocks = append(blocks, BlockRef{ID: 3, Rel: rel, Block: childBlk, SameRel: true})
	} else if childBlk != storage.InvalidBlockNumber {
		return nil, fmt.Errorf("wal: btree-split at level 0 must not carry child block %d", childBlk)
	}
	return framedAssemble(RmgrBtree, info, 0, mainData, withFullPageImage(blocks, images))
}

// sizeOfXLogBtreeVacuumData is PG's SizeOfBtreeVacuum: ndeleted(2) +
// nupdated(2).
const sizeOfXLogBtreeVacuumData = 4

// EncodeBtreeVacuumPG builds a PostgreSQL RM_BTREE vacuum record
// (XLOG_BTREE_VACUUM opcode), shaped for upstream `btree_xlog_vacuum`
// (nbtxlog.c:479-528):
//
//	main data: xl_btree_vacuum{ndeleted, nupdated}
//	block 0:   the leaf page. Either
//	           (a) block data = the ndeleted deleted offset numbers (uint16
//	               each, ascending), no image — the incremental form; or
//	           (b) a full-page image with ndeleted = nupdated = 0.
//
// M0130-S11.5c. The previous form carried NO main data at all, only the image.
// Unlike newroot/split that is not outright unreplayable — upstream dereferences
// `xlrec` only under BLK_NEEDS_REDO, which an applied image skips — but the
// record still lies to everything that reads it without replaying it, starting
// with `pg_waldump`'s `btree_desc`, which prints ndeleted/nupdated off the end
// of a zero-length main-data area. Both forms below now carry the struct.
//
// Which form is chosen is decided by asking whether the deletion DESCRIBES what
// the primary did, not by trusting the caller: `btree.CheckVacuumDelete` replays
// the offsets against the pre-vacuum page and compares the result with the page
// VACUUM actually wrote. It says no in two cases goopg's vacuum reaches and PG's
// does not:
//
//   - the page carried POSTING LISTS. goopg's vacuum filters an EXPANDED item
//     list (one entry per TID) and re-marshals the survivors individually, so a
//     posting tuple that lost one TID — or none — comes back as several ordinary
//     tuples. Upstream keeps it a posting tuple and describes the change with
//     `xl_btree_update` (nupdated), which is a rewrite of one item, not a change
//     of the page's item count. goopg never emits nupdated > 0.
//   - the page went EMPTY. VACUUM then also stamps BTDeleted|BTHalfDead (phase 1
//     of page deletion), and no `btree_xlog_vacuum` sets those flags.
//
// The caller may also pass deleted = nil outright (the dedup-recovery rewrite in
// _bt_insertonpg's fallback path reuses this record for a page rewrite that is a
// CONSOLIDATION, not a deletion — there are no deleted offsets to name).
//
// The image form is upstream-legal for the same reason block 0 of the split
// record is: redo takes BLK_RESTORED and skips the incremental arm entirely.
// xl_xid = 0 (index maintenance is not a logical user-data event).
func EncodeBtreeVacuumPG(rel storage.RelFileNode, blk storage.BlockNumber, prePage, page storage.Page, deleted []uint16, updates []storage.BtreePostingUpdate, images ...storage.Page) ([]byte, error) {
	if len(page) != storage.BlockSize {
		return nil, fmt.Errorf("wal: btree-vacuum page must be %d bytes", storage.BlockSize)
	}
	incremental := len(deleted)+len(updates) > 0 && len(prePage) == storage.BlockSize &&
		nbtree.CheckVacuumDelete(prePage, page, deleted, updates...) == nil

	mainData := make([]byte, sizeOfXLogBtreeVacuumData)
	var block BlockRef
	if incremental {
		// Block data in _bt_delitems_vacuum's order (nbtxlog.h): deleted
		// offsets, updated offsets, then one xl_btree_update per updated
		// offset — the layout decodeXLogBtreeDeletePayload reads back.
		binary.LittleEndian.PutUint16(mainData[0:2], uint16(len(deleted)))
		binary.LittleEndian.PutUint16(mainData[2:4], uint16(len(updates)))
		blockData := make([]byte, 0, 2*(len(deleted)+2*len(updates)))
		for _, off := range deleted {
			blockData = binary.LittleEndian.AppendUint16(blockData, off)
		}
		for _, u := range updates {
			blockData = binary.LittleEndian.AppendUint16(blockData, u.Offset)
		}
		for _, u := range updates {
			blockData = binary.LittleEndian.AppendUint16(blockData, uint16(len(u.DeleteTIDs)))
			for _, t := range u.DeleteTIDs {
				blockData = binary.LittleEndian.AppendUint16(blockData, t)
			}
		}
		block = BlockRef{ID: 0, Rel: rel, Block: blk, Data: blockData}
	} else {
		block = BlockRef{ID: 0, Rel: rel, Block: blk, Image: &FullPageImage{Page: page, Apply: true}}
	}
	return framedAssemble(RmgrBtree, xlogBtreeVacuum, 0, mainData, withFullPageImage([]BlockRef{block}, images))
}

// sizeOfXLogBtreeNewRootData is PG's SizeOfBtreeNewroot: rootblk(4) + level(4).
const sizeOfXLogBtreeNewRootData = 8

// sizeOfXLogBtreeMetadata is sizeof(xl_btree_metadata): six uint32 fields, a
// bool, and 3 bytes of tail padding to the struct's 4-byte alignment. PG's
// _bt_restore_meta asserts the block-data length is EXACTLY this, so the
// padding is part of the wire format, not an artefact.
const sizeOfXLogBtreeMetadata = 28

// encodeXLogBtreeMetadata serialises a metapage as PG's xl_btree_metadata
// (nbtxlog.h). btm_magic and btm_last_cleanup_num_heap_tuples are NOT carried:
// upstream's redo re-asserts the magic and resets num_heap_tuples to -1.0.
func encodeXLogBtreeMetadata(m nbtree.PGBTMetaPage) []byte {
	out := make([]byte, sizeOfXLogBtreeMetadata)
	binary.LittleEndian.PutUint32(out[0:4], m.Version)
	binary.LittleEndian.PutUint32(out[4:8], uint32(m.Root))
	binary.LittleEndian.PutUint32(out[8:12], m.Level)
	binary.LittleEndian.PutUint32(out[12:16], uint32(m.FastRoot))
	binary.LittleEndian.PutUint32(out[16:20], m.FastLevel)
	binary.LittleEndian.PutUint32(out[20:24], m.LastCleanupNumDelpages)
	if m.AllEqualImage {
		out[24] = 1
	}
	return out
}

// decodeXLogBtreeMetadata is encodeXLogBtreeMetadata's inverse.
func decodeXLogBtreeMetadata(b []byte) (nbtree.PGBTMetaPage, error) {
	if len(b) != sizeOfXLogBtreeMetadata {
		return nbtree.PGBTMetaPage{}, fmt.Errorf("wal: xl_btree_metadata is %d bytes, want %d", len(b), sizeOfXLogBtreeMetadata)
	}
	le := binary.LittleEndian
	return nbtree.PGBTMetaPage{
		Version:                le.Uint32(b[0:4]),
		Root:                   storage.BlockNumber(le.Uint32(b[4:8])),
		Level:                  le.Uint32(b[8:12]),
		FastRoot:               storage.BlockNumber(le.Uint32(b[12:16])),
		FastLevel:              le.Uint32(b[16:20]),
		LastCleanupNumDelpages: le.Uint32(b[20:24]),
		AllEqualImage:          b[24] != 0,
	}, nil
}

// EncodeBtreeNewRootPG builds a PostgreSQL RM_BTREE new-root record
// (XLOG_BTREE_NEWROOT opcode), byte-faithful to upstream `_bt_newroot`
// (nbtinsert.c:2556-2597). M0130-S11.5a replaced the previous full-page-image
// form: an FPI-only record has a PG-shaped HEADER but no `xl_btree_newroot` main
// data, and a real PG standby's `btree_xlog_newroot` reads that struct
// unconditionally — the images made goopg↔goopg replay work while leaving the
// record unreplayable by the engine it is shaped for.
//
//	main data: xl_btree_newroot{rootblk, level}
//	block 0:   the new root, WILL_INIT, block data = its item area in
//	           `_bt_restore_page` order (level > 0 only; a level-0 root is empty)
//	block 1:   the left child, so redo can clear its incomplete-split flag
//	           (level > 0 only — upstream's redo touches block 1 under exactly
//	           the same condition)
//	block 2:   the metapage, WILL_INIT, block data = xl_btree_metadata
//
// `level` and the item area come from rootPage, and the metadata from metaPage,
// so the caller cannot describe the record inconsistently with the pages it is
// logging. xl_xid = 0 (index changes are not logical user-data events).
//
// The level-0 case has no upstream counterpart in `_bt_newroot` (upstream never
// builds a leaf root through it); goopg reaches it from VACUUM's root reset
// (`resetToEmptyRoot`). It is nonetheless exactly what upstream's redo handles:
// `btree_xlog_newroot` initialises the page, sets BTP_ROOT|BTP_LEAF for level 0
// and skips both the item restore and block 1.
func EncodeBtreeNewRootPG(rel storage.RelFileNode, rootBlk storage.BlockNumber, rootPage storage.Page, leftChildBlk storage.BlockNumber, metaBlk storage.BlockNumber, metaPage storage.Page, images ...storage.Page) ([]byte, error) {
	if len(rootPage) != storage.BlockSize || len(metaPage) != storage.BlockSize {
		return nil, fmt.Errorf("wal: btree-newroot root/meta page must be %d bytes", storage.BlockSize)
	}
	level := nbtree.ReadPGOpaque(rootPage).Level
	mainData := make([]byte, sizeOfXLogBtreeNewRootData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(rootBlk))
	binary.LittleEndian.PutUint32(mainData[4:8], level)

	blocks := []BlockRef{{ID: 0, Rel: rel, Block: rootBlk, WillInit: true}}
	if level > 0 {
		if leftChildBlk == storage.InvalidBlockNumber {
			return nil, fmt.Errorf("wal: btree-newroot at level %d has no left child block", level)
		}
		data, err := nbtree.PGRestorePageData(rootPage)
		if err != nil {
			return nil, fmt.Errorf("wal: btree-newroot root items: %w", err)
		}
		blocks[0].Data = data
		blocks = append(blocks, BlockRef{ID: 1, Rel: rel, Block: leftChildBlk, SameRel: true})
	}
	blocks = append(blocks, BlockRef{
		ID: 2, Rel: rel, Block: metaBlk, SameRel: true, WillInit: true,
		Data: encodeXLogBtreeMetadata(nbtree.ReadPGMetaPage(metaPage)),
	})
	return framedAssemble(RmgrBtree, xlogBtreeNewRoot, 0, mainData, withFullPageImage(blocks, images))
}

// sizeOfXLogBtreeMarkPageHalfDeadData is PG's SizeOfBtreeMarkPageHalfDead:
// poffset(2) + 2 bytes of C alignment padding + leafblk(4) + leftblk(4) +
// rightblk(4) + topparent(4) = 20. The padding is part of the wire format —
// upstream casts the main-data area straight to the struct.
const sizeOfXLogBtreeMarkPageHalfDeadData = 20

// EncodeBtreeMarkPageHalfDeadPG builds a PostgreSQL RM_BTREE phase-1
// page-deletion record (XLOG_BTREE_MARK_PAGE_HALFDEAD opcode), shaped for
// upstream `btree_xlog_mark_page_halfdead` (nbtxlog.c:762-848) and emitted by
// `_bt_mark_page_halfdead` (nbtpage.c):
//
//	main data: xl_btree_mark_page_halfdead{poffset, leafblk, leftblk, rightblk,
//	                                       topparent}
//	block 0:   the leaf, WILL_INIT, no block data — redo recreates the half-dead
//	           page from the main data alone
//	block 1:   the to-be-deleted subtree's parent, so redo can remove the
//	           downlink
//
// M0130-S11.5d-1. The record goopg emitted before this
// (`EncodeBtreeMarkPageHalfDead`, RecordKind 25) carried leafblk plus a flags
// word and NO registered blocks at all, under a header that nevertheless
// announced RM_BTREE/XLOG_BTREE_MARK_PAGE_HALFDEAD. That is the same trap
// S11.5a found under newroot, one degree worse: upstream's redo does not merely
// misread the main data, it calls `XLogInitBufferForRedo(record, 0)`
// unconditionally, and a block id that was never registered is a PANIC in
// `XLogReadBufferForRedoExtended`, not a bad page. A standby therefore dies on
// the first goopg page deletion rather than diverging quietly.
//
// `leftblk`/`rightblk` are read off leafPage rather than taken from the caller,
// for the same reason EncodeBtreeNewRootPG derives level from the page it logs:
// the record must not be able to describe a page differently from the page.
//
// `topparent` is InvalidBlockNumber when the leaf is itself the top of the
// subtree being deleted — upstream writes exactly that when `topparent ==
// leafblkno`. `poffset` is a PHYSICAL OffsetNumber in the parent.
// xl_xid = 0 (index maintenance is not a logical user-data event).
func EncodeBtreeMarkPageHalfDeadPG(rel storage.RelFileNode, leafBlk storage.BlockNumber, leafPage storage.Page, parentBlk storage.BlockNumber, poffset uint16, topparent storage.BlockNumber, images ...storage.Page) ([]byte, error) {
	if len(leafPage) != storage.BlockSize {
		return nil, fmt.Errorf("wal: btree-mark-halfdead leaf page must be %d bytes", storage.BlockSize)
	}
	if parentBlk == storage.InvalidBlockNumber {
		// Upstream registers block 1 unconditionally and its redo reads it
		// unconditionally; a root-only tree never reaches _bt_mark_page_halfdead
		// because a root is not deletable.
		return nil, fmt.Errorf("wal: btree-mark-halfdead has no parent block")
	}
	if poffset == 0 {
		return nil, fmt.Errorf("wal: btree-mark-halfdead poffset 0 is not a valid OffsetNumber")
	}
	if topparent == leafBlk {
		return nil, fmt.Errorf("wal: btree-mark-halfdead topparent %d must be InvalidBlockNumber when it is the leaf itself", topparent)
	}
	op := nbtree.ReadPGOpaque(leafPage)
	mainData := make([]byte, sizeOfXLogBtreeMarkPageHalfDeadData)
	binary.LittleEndian.PutUint16(mainData[0:2], poffset)
	binary.LittleEndian.PutUint32(mainData[4:8], uint32(leafBlk))
	binary.LittleEndian.PutUint32(mainData[8:12], uint32(op.Prev))
	binary.LittleEndian.PutUint32(mainData[12:16], uint32(op.Next))
	binary.LittleEndian.PutUint32(mainData[16:20], uint32(topparent))

	return framedAssemble(RmgrBtree, xlogBtreeMarkPageHalfDead, 0, mainData, withFullPageImage([]BlockRef{
		{ID: 0, Rel: rel, Block: leafBlk, WillInit: true},
		{ID: 1, Rel: rel, Block: parentBlk, SameRel: true},
	}, images))
}

// sizeOfXLogBtreeUnlinkPageData is PG's SizeOfBtreeUnlinkPage:
// leftsib(4) + rightsib(4) + level(4) + 4 bytes of C alignment padding +
// safexid(8) + leafleftsib(4) + leafrightsib(4) + leaftopparent(4) = 36. The
// padding exists because FullTransactionId is a uint64 and therefore 8-byte
// aligned; like every other main-data struct it is cast, not parsed, so the
// hole is wire format. 36 is `offsetof(leaftopparent) + sizeof(BlockNumber)` —
// upstream registers the offsetof size, not sizeof(struct), so the record does
// NOT carry the struct's own 4 bytes of trailing padding.
const sizeOfXLogBtreeUnlinkPageData = 36

// BtreeUnlinkPagePGRequest is the input to EncodeBtreeUnlinkPagePG. The record's
// link/level fields are deliberately NOT in it: they are read off the pages
// being logged (see EncodeBtreeUnlinkPagePG).
type BtreeUnlinkPagePGRequest struct {
	Rel storage.RelFileNode
	// TargetBlk / TargetPage are the page being unlinked. TargetPage may be
	// either its pre- or post-mutation image: the unlink preserves btpo_prev,
	// btpo_next and btpo_level, which are the only fields read from it.
	TargetBlk  storage.BlockNumber
	TargetPage storage.Page
	// SafeXid is the FullTransactionId stamped by BTPageSetDeleted — upstream's
	// `ReadNextFullTransactionId()` at deletion time, the XID from which the
	// block becomes recyclable.
	SafeXid uint64
	// LeafBlk is the half-dead leaf at the bottom of the subtree being deleted.
	// It equals TargetBlk on the last (or only) page of the subtree, in which
	// case LeafPage must be nil and no block 3 is registered.
	LeafBlk  storage.BlockNumber
	LeafPage storage.Page
	// MetaBlk / MetaPage make this the XLOG_BTREE_UNLINK_PAGE_META variant.
	// MetaBlk is storage.InvalidBlockNumber when the metapage is untouched.
	MetaBlk  storage.BlockNumber
	MetaPage storage.Page
	// Images are the full-page images to attach, by block reference.
	Images []storage.Page
}

// EncodeBtreeUnlinkPagePG builds a PostgreSQL RM_BTREE phase-2 page-deletion
// record (XLOG_BTREE_UNLINK_PAGE, or …_META when a metapage is supplied),
// shaped for upstream `btree_xlog_unlink_page` (nbtxlog.c:850-1005) and emitted
// by `_bt_unlink_halfdead_page` (nbtpage.c:2680-2740):
//
//	main data: xl_btree_unlink_page{leftsib, rightsib, level, safexid,
//	                                leafleftsib, leafrightsib, leaftopparent}
//	block 0:   the target, WILL_INIT, no data — redo rewrites it as an empty
//	           deleted page from the main data alone
//	block 1:   the left sibling, ONLY when the target has one
//	block 2:   the right sibling, unconditionally
//	block 3:   the half-dead leaf, ONLY when the target is an internal page —
//	           WILL_INIT, no data, redo recreates it with the next child down
//	block 4:   the metapage on the _META variant, WILL_INIT + xl_btree_metadata
//
// M0130-S11.5d-2, the second half of the pair S11.5d-1 started. goopg's native
// `RecordKindBtreeUnlinkPage` covers BOTH phases in one record and is emitted
// under this same RM_BTREE/0x80 header, so a standby reading it hits the same
// class of failure S11.5d-1 documented for phase 1: the main data is read as a
// struct it is not, and `XLogInitBufferForRedo(record, 0)` PANICs on a block id
// that was never registered.
//
// Every structural field is read off a page rather than accepted from the
// caller, the discipline S11.5a/S11.5d-1 established — the record must not be
// able to describe a page differently from the page it logs. `leftsib`,
// `rightsib` and `level` come from the target's opaque; `leafleftsib` and
// `leafrightsib` from the leaf's; `leaftopparent` from the leaf's dummy high
// key, which is where `_bt_unlink_halfdead_page` has just written it (nbtpage.c
// BTreeTupleSetTopParent(leafhikey, leaftopparent)) and where the NEXT
// invocation will read it back from.
//
// A rightmost target is refused rather than encoded: upstream's redo reads block
// 2 unconditionally, so "no right sibling" has no representation in this record
// at all — which is consistent, because `_bt_pagedel` never deletes a rightmost
// page (it would have to update the parent's high key).
//
// xl_xid = 0 (index maintenance is not a logical user-data event).
func EncodeBtreeUnlinkPagePG(req BtreeUnlinkPagePGRequest) ([]byte, error) {
	if len(req.TargetPage) != storage.BlockSize {
		return nil, fmt.Errorf("wal: btree-unlink-page target page must be %d bytes", storage.BlockSize)
	}
	op := nbtree.ReadPGOpaque(req.TargetPage)
	leftsib, rightsib, level := op.Prev, op.Next, op.Level
	if rightsib == nbtree.PNone {
		return nil, fmt.Errorf("wal: btree-unlink-page target %d is rightmost; upstream redo reads block 2 unconditionally", req.TargetBlk)
	}
	if leftsib == req.TargetBlk || rightsib == req.TargetBlk {
		return nil, fmt.Errorf("wal: btree-unlink-page target %d is its own sibling", req.TargetBlk)
	}

	// Upstream's own values for the target-is-leaf case: the leaf's links ARE
	// the target's, and there is no next child down because this is the last
	// page of the subtree being deleted.
	leafleftsib, leafrightsib := leftsib, rightsib
	leaftopparent := storage.InvalidBlockNumber
	blocks := []BlockRef{{ID: 0, Rel: req.Rel, Block: req.TargetBlk, WillInit: true}}
	if leftsib != nbtree.PNone {
		blocks = append(blocks, BlockRef{ID: 1, Rel: req.Rel, Block: leftsib, SameRel: true})
	}
	blocks = append(blocks, BlockRef{ID: 2, Rel: req.Rel, Block: rightsib, SameRel: true})

	if req.LeafBlk != req.TargetBlk {
		if level == 0 {
			return nil, fmt.Errorf("wal: btree-unlink-page leaf %d differs from level-0 target %d", req.LeafBlk, req.TargetBlk)
		}
		if len(req.LeafPage) != storage.BlockSize {
			return nil, fmt.Errorf("wal: btree-unlink-page internal target needs the half-dead leaf page")
		}
		leafOp := nbtree.ReadPGOpaque(req.LeafPage)
		if leafOp.Flags&nbtree.BTPHalfDead == 0 {
			return nil, fmt.Errorf("wal: btree-unlink-page leaf %d is not half-dead", req.LeafBlk)
		}
		hikey, ok, err := nbtree.PGHighKeyRaw(req.LeafPage)
		if err != nil {
			return nil, fmt.Errorf("wal: btree-unlink-page leaf high key: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("wal: btree-unlink-page half-dead leaf %d has no top-parent high key", req.LeafBlk)
		}
		leafleftsib, leafrightsib = leafOp.Prev, leafOp.Next
		leaftopparent = nbtree.BTreeTupleGetDownLink(hikey)
		// Upstream's Assert: a valid leaftopparent means there is still a level
		// between the leaf and the target, so the target sits at level > 1.
		if leaftopparent != storage.InvalidBlockNumber && level <= 1 {
			return nil, fmt.Errorf("wal: btree-unlink-page leaftopparent %d at target level %d (want > 1)", leaftopparent, level)
		}
		blocks = append(blocks, BlockRef{ID: 3, Rel: req.Rel, Block: req.LeafBlk, SameRel: true, WillInit: true})
	} else if req.LeafPage != nil {
		return nil, fmt.Errorf("wal: btree-unlink-page target %d is the leaf; no separate leaf page may be logged", req.TargetBlk)
	}

	info := xlogBtreeUnlinkPage
	if req.MetaBlk != storage.InvalidBlockNumber {
		if len(req.MetaPage) != storage.BlockSize {
			return nil, fmt.Errorf("wal: btree-unlink-page meta page must be %d bytes", storage.BlockSize)
		}
		blocks = append(blocks, BlockRef{
			ID: 4, Rel: req.Rel, Block: req.MetaBlk, SameRel: true, WillInit: true,
			Data: encodeXLogBtreeMetadata(nbtree.ReadPGMetaPage(req.MetaPage)),
		})
		info = xlogBtreeUnlinkPageMeta
	}

	mainData := make([]byte, sizeOfXLogBtreeUnlinkPageData)
	le := binary.LittleEndian
	le.PutUint32(mainData[0:4], uint32(leftsib))
	le.PutUint32(mainData[4:8], uint32(rightsib))
	le.PutUint32(mainData[8:12], level)
	le.PutUint64(mainData[16:24], req.SafeXid)
	le.PutUint32(mainData[24:28], uint32(leafleftsib))
	le.PutUint32(mainData[28:32], uint32(leafrightsib))
	le.PutUint32(mainData[32:36], uint32(leaftopparent))

	return framedAssemble(RmgrBtree, info, 0, mainData, withFullPageImage(blocks, req.Images))
}

// EncodePageImagePG builds a PostgreSQL RM_XLOG standalone full-page-image record
// (XLOG_FPI opcode) carrying the page as a block-0 apply-FPI. goopg's first-touch
// FPI anchor (storage.Pool.maybeEmitFPI) captures the exact page bytes, so this
// reuses the A0 FPI encoder: the free-space hole [pd_lower:pd_upper] is removed on
// the wire (matching PG with wal_compression=off), so the record is smaller than
// the native EncodePageImage's full 8 KiB body. BKPIMAGE_APPLY makes replay
// (replayDecodedXLogHeapFPIBlocks via the RmgrXLog/XLOG_FPI decoded arm) restore
// the image and stamp pd_lsn to the record LSN — identical to the native
// replayPageImage and to PG's XLOG_FPI redo. No main-data is carried; xl_xid = 0.
func EncodePageImagePG(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page) ([]byte, error) {
	if len(page) != storage.BlockSize {
		return nil, fmt.Errorf("wal: page image must be %d bytes", storage.BlockSize)
	}
	blocks := []BlockRef{{ID: 0, Rel: rel, Block: blk, Image: &FullPageImage{Page: page, Apply: true}}}
	return framedAssemble(RmgrXLog, xlogXLogFPI, 0, nil, blocks)
}

// EncodeHintImagePG is EncodePageImagePG for a hint-bit change
// (XLogSaveBufferForHint): XLOG_FPI_FOR_HINT.
func EncodeHintImagePG(rel storage.RelFileNode, blk storage.BlockNumber, page storage.Page) ([]byte, error) {
	blocks := []BlockRef{{ID: 0, Rel: rel, Block: blk, Image: &FullPageImage{Page: page, Apply: true}}}
	return framedAssemble(RmgrXLog, xlogXLogFPIForHint, 0, nil, blocks)
}

// EncodeSmgrCreatePG builds a PostgreSQL RM_SMGR relation-file-creation record
// (XLOG_SMGR_CREATE opcode) with an `xl_smgr_create` main-data body
// (RelFileLocator{spcOid,dbOid,relNumber} + ForkNumber, 16 bytes) and no block
// ref — mirroring PG's log_smgrcreate. The default tablespace (goopg's TblOid=0)
// encodes as pgDefaultTableSpaceOID (1663), matching the A0 assembler's
// RelFileLocator convention. The record carries the creating transaction's xid
// in the header (PG stamps it via XLogInsert): this is both PG-faithful and what
// makes the record route to the decoded replay path — a main-data-only record
// reaches replayDecodedXLogRecord only when nativeHeaderMatchesMainData is false,
// and a non-zero header xid mismatches classifyXLogRecord's always-zero xid.
// (Bootstrap creates legitimately pass xid=0; those relations live in
// pg_default/pg_global whose spcOid low byte is not a native RecordKind, so they
// still route correctly.) Replay: the RmgrStorage/XLOG_SMGR_CREATE decoded arm
// decodes the body and calls applySmgrCreate — identical to native replaySmgrCreate.
func EncodeSmgrCreatePG(rel storage.RelFileNode, xid storage.TransactionID) ([]byte, error) {
	spc := rel.TblOid
	switch {
	case rel.DBOid == 0:
		// Shared catalog in global/ — spcOid=1664/dbOid=0 (B4.1a). Not
		// exercised today (every shared catalog's files pre-exist from
		// initdb), but keeps DBOid==0 ⟺ spcOid=1664 coherent with the
		// block-ref encoder above.
		spc = pgGlobalTableSpaceOID
	case spc == 0:
		spc = storage.DatabaseTablespace(rel.DBOid)
	}
	mainData := make([]byte, 0, 16)
	mainData = binary.LittleEndian.AppendUint32(mainData, spc)
	mainData = binary.LittleEndian.AppendUint32(mainData, storage.StorageDBOid(rel.DBOid))
	mainData = binary.LittleEndian.AppendUint32(mainData, rel.RelOid)
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(rel.Fork))
	return framedAssemble(RmgrStorage, xlogSmgrCreate, uint32(xid), mainData, nil)
}

// SMGR_TRUNCATE_* flags (catalog/storage_xlog.h): which forks an
// xl_smgr_truncate record truncates.
const (
	SmgrTruncateHeap uint32 = 0x0001
	SmgrTruncateVM   uint32 = 0x0002
	SmgrTruncateFSM  uint32 = 0x0004
	SmgrTruncateAll  uint32 = SmgrTruncateHeap | SmgrTruncateVM | SmgrTruncateFSM
)

// EncodeSmgrTruncatePG builds PostgreSQL's RM_SMGR XLOG_SMGR_TRUNCATE record,
// as RelationTruncate (catalog/storage.c) logs it: an xl_smgr_truncate main
// data body (BlockNumber blkno, RelFileLocator, int flags), no block ref, and
// XLR_SPECIAL_REL_UPDATE in xl_info. blkno is the number of main-fork blocks
// that survive; RelationTruncate always passes SMGR_TRUNCATE_ALL.
// M0149-0002.
func EncodeSmgrTruncatePG(rel storage.RelFileNode, blkno storage.BlockNumber, flags uint32, xid storage.TransactionID) ([]byte, error) {
	spc := rel.TblOid
	switch {
	case rel.DBOid == 0:
		spc = pgGlobalTableSpaceOID
	case spc == 0:
		spc = storage.DatabaseTablespace(rel.DBOid)
	}
	mainData := make([]byte, 0, 20)
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(blkno))
	mainData = binary.LittleEndian.AppendUint32(mainData, spc)
	mainData = binary.LittleEndian.AppendUint32(mainData, storage.StorageDBOid(rel.DBOid))
	mainData = binary.LittleEndian.AppendUint32(mainData, rel.RelOid)
	mainData = binary.LittleEndian.AppendUint32(mainData, flags)
	return framedAssemble(RmgrStorage, xlogSmgrTruncate|XLRSpecialRelUpdate, uint32(xid), mainData, nil)
}

// EncodeTblspcCreatePG builds a PostgreSQL RM_TBLSPC tablespace-create record
// (XLOG_TBLSPC_CREATE) with an `xl_tblspc_create_rec` main-data body
// (ts_id Oid + null-terminated ts_path) and no block ref, mirroring PG's
// CreateTableSpace XLogInsert (commands/tablespace.c). location is the LOCATION
// string (empty for an in-place tablespace); PG's tblspc_redo recreates the
// pg_tblspc/<oid> directory/symlink from it. The record carries the creating
// xid in the header so it routes to the decoded replay path (same contract as
// EncodeSmgrCreatePG). B4.1d.
func EncodeTblspcCreatePG(tsOID uint32, location string, xid storage.TransactionID) ([]byte, error) {
	mainData := make([]byte, 0, 4+len(location)+1)
	mainData = binary.LittleEndian.AppendUint32(mainData, tsOID)
	mainData = append(mainData, []byte(location)...)
	mainData = append(mainData, 0) // ts_path null terminator
	return framedAssemble(RmgrTblspc, xlogTblspcCreate, uint32(xid), mainData, nil)
}

// EncodeTblspcDropPG builds a PostgreSQL RM_TBLSPC tablespace-drop record
// (XLOG_TBLSPC_DROP) with an `xl_tblspc_drop_rec` main-data body (ts_id Oid)
// and no block ref, mirroring PG's DropTableSpace XLogInsert. B4.1d.
func EncodeTblspcDropPG(tsOID uint32, xid storage.TransactionID) ([]byte, error) {
	mainData := binary.LittleEndian.AppendUint32(make([]byte, 0, 4), tsOID)
	return framedAssemble(RmgrTblspc, xlogTblspcDrop, uint32(xid), mainData, nil)
}

// EncodeDbaseCreateWalLogPG builds a PostgreSQL RM_DBASE create record using the
// WAL_LOG strategy (XLOG_DBASE_CREATE_WAL_LOG) with an
// `xl_dbase_create_wal_log_rec` main-data body {db_id Oid, tablespace_id Oid},
// mirroring PG's CreateDatabaseUsingWalLog (commands/dbcommands.c). Its redo
// creates base/<db_id>/ (+ PG_VERSION); the copied relation blocks follow as
// separate full-page-image records (EncodePageImagePG) so a standby reconstructs
// goopg's exact new-database files. B4.6 Stage 3.
func EncodeDbaseCreateWalLogPG(dbOID, tsOID uint32, xid storage.TransactionID) ([]byte, error) {
	mainData := make([]byte, 0, 8)
	mainData = binary.LittleEndian.AppendUint32(mainData, dbOID)
	mainData = binary.LittleEndian.AppendUint32(mainData, tsOID)
	return framedAssemble(RmgrDbase, xlogDbaseCreateWalLog, uint32(xid), mainData, nil)
}

// EncodeDbaseCreateFileCopyPG builds PG's RM_DBASE XLOG_DBASE_CREATE_FILE_COPY
// record: xl_dbase_create_file_copy_rec {db_id, tablespace_id, src_db_id,
// src_tablespace_id} (dbcommands_xlog.h), logged once per copied tablespace
// directory by CreateDatabaseUsingFileCopy. Its redo copies the source
// directory into the new one (applyDbaseCreateFileCopy). M0149-0030b.
func EncodeDbaseCreateFileCopyPG(dbOID, tsOID, srcDBOID, srcTsOID uint32, xid storage.TransactionID) ([]byte, error) {
	mainData := make([]byte, 0, 16)
	mainData = binary.LittleEndian.AppendUint32(mainData, dbOID)
	mainData = binary.LittleEndian.AppendUint32(mainData, tsOID)
	mainData = binary.LittleEndian.AppendUint32(mainData, srcDBOID)
	mainData = binary.LittleEndian.AppendUint32(mainData, srcTsOID)
	return framedAssemble(RmgrDbase, xlogDbaseCreateFileCopy, uint32(xid), mainData, nil)
}

// EncodeDbaseDropPG builds a PostgreSQL RM_DBASE drop record (XLOG_DBASE_DROP)
// with an `xl_dbase_drop_rec` main-data body {db_id Oid, ntablespaces int32,
// tablespace_ids[] Oid}, mirroring PG's dropdb XLogInsert. goopg databases all
// live in the default tablespace, so tsOIDs is normally [1663]. Its redo removes
// base/<db_id>/ (per tablespace). B4.6 Stage 3.
func EncodeDbaseDropPG(dbOID uint32, tsOIDs []uint32, xid storage.TransactionID) ([]byte, error) {
	mainData := make([]byte, 0, 8+4*len(tsOIDs))
	mainData = binary.LittleEndian.AppendUint32(mainData, dbOID)
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(len(tsOIDs)))
	for _, ts := range tsOIDs {
		mainData = binary.LittleEndian.AppendUint32(mainData, ts)
	}
	return framedAssemble(RmgrDbase, xlogDbaseDrop, uint32(xid), mainData, nil)
}

// clogXactsPerPage is PostgreSQL's CLOG_XACTS_PER_PAGE: 2 status bits per xact →
// 4 xacts per byte → BLCKSZ*4 per CLOG page. Used to derive xl_clog_truncate's
// pageno from the oldest surviving xid (matches mvcc.clogXactsPerPage).
const clogXactsPerPage = storage.BlockSize * 4

// EncodeClogTruncatePG builds a PostgreSQL RM_CLOG truncation record
// (CLOG_TRUNCATE opcode) with an `xl_clog_truncate` main-data body
// (pageno int64, oldestXact TransactionId, oldestXactDb Oid — 16 bytes) and no
// block ref, mirroring PG's WriteTruncateXlogRec. The header xl_xid is 0 (PG's
// clog truncation is a maintenance op with no current transaction), so routing
// to the decoded replay path relies on the native-size guard in
// nativeHeaderMatchesMainData (a native RecordKindClogTruncate body is 5 bytes,
// this is 16) rather than an xid mismatch. Physical replay is a no-op; the
// truncation is re-applied by the initdb clog-recovery scan (replayCLogFromWAL).
func EncodeClogTruncatePG(oldestXid storage.TransactionID, oldestXactDb uint32) ([]byte, error) {
	pageno := int64(uint64(oldestXid) / uint64(clogXactsPerPage))
	mainData := make([]byte, 0, 16)
	mainData = binary.LittleEndian.AppendUint64(mainData, uint64(pageno))
	mainData = binary.LittleEndian.AppendUint32(mainData, uint32(oldestXid))
	mainData = binary.LittleEndian.AppendUint32(mainData, oldestXactDb)
	return framedAssemble(RmgrCLOG, xlogClogTruncate, 0, mainData, nil)
}

// EncodeCheckpointPG builds a PostgreSQL RM_XLOG checkpoint record carrying the
// 88-byte CheckPoint struct as main data, tagged with the EXPLICIT opcode —
// XLOG_CHECKPOINT_SHUTDOWN (0x00) or XLOG_CHECKPOINT_ONLINE (0x10) — via the
// assembled-record path (A9-checkpoint-opcode). This replaces classifyXLogRecord's
// retired classify-by-len==88 hack, which could only ever stamp SHUTDOWN.
//
// oldestActiveXid follows upstream CreateCheckPoint (xlog.c): the caller passes
// InvalidTransactionId (0) for a shutdown checkpoint — recovery derives the value
// from PrescanPreparedTransactions on that path — and the oldest running xid
// (nextXid when none) for an online one. An ONLINE checkpoint MUST be preceded by
// an XLOG_RUNNING_XACTS record (EncodeRunningXactsPG) or a hot-standby PG never
// reaches STANDBY_SNAPSHOT_READY; the checkpointer owns that pairing.
//
// Routing: the header xid is 0 and the main data is 88 bytes, but no RecordKind
// maps to (RmgrXLog, 0x00|0x10) in recordKindToRmgrInfo, so
// nativeHeaderMatchesMainData can never match — the record always reaches the
// decoded replay path (a recognised no-op; checkpoint consumers are the
// header-driven isCheckpointRecord/replayStart, not replay).
func EncodeCheckpointPG(shutdown bool, redoLSN0 uint64, tli uint32, nextXid uint64, nextOid uint32, oldestActiveXid uint32) ([]byte, error) {
	return EncodeCheckpointPGFields(shutdown, CheckPointFields{
		RedoLSN0:        redoLSN0,
		ThisTLI:         tli,
		NextXid:         nextXid,
		NextOid:         nextOid,
		OldestActiveXid: oldestActiveXid,
	})
}

// EncodeCheckpointPGFields is EncodeCheckpointPG over the full
// CheckPointFields set (M0131-S18.4). The runtime checkpointer uses this
// form so the live timeline, full_page_writes and multixact counters
// reach the record; EncodeCheckpointPG stays as the narrow constructor
// for callers that only know the four historical values.
func EncodeCheckpointPGFields(shutdown bool, f CheckPointFields) ([]byte, error) {
	mainData := encodeCheckPointStruct(f)
	body, err := assembleXLogRecord(mainData, nil)
	if err != nil {
		return nil, err
	}
	info := xlogCheckpointOnline
	if shutdown {
		info = xlogCheckpointShutdown
	}
	return framePGAssembled(RmgrXLog, info, 0, body), nil
}

// EncodeCheckpointRedoPG builds the PG17+ RM_XLOG XLOG_CHECKPOINT_REDO record
// that marks the redo point of an ONLINE checkpoint (upstream CreateCheckPoint,
// xlog.c:7099: "the LSN at which it starts becomes the new redo pointer").
// Recovery reads the record at CheckPoint.redo and FATALs with "unexpected
// record type found at redo point" unless it is exactly this. Main data is the
// 4-byte wal_level (replica=1), included upstream for the WAL summarizer.
// Shutdown checkpoints don't emit it — the checkpoint record itself marks redo.
func EncodeCheckpointRedoPG() ([]byte, error) {
	mainData := binary.LittleEndian.AppendUint32(make([]byte, 0, 4), 1) // wal_level=replica
	return framedAssemble(RmgrXLog, xlogCheckpointRedo, 0, mainData, nil)
}

// EncodeHeapVisiblePG builds PG's RM_HEAP2 XLOG_HEAP2_VISIBLE record for a
// visibility-map set (log_heap_visible, heapam.c): main data
// xl_heap_visible{snapshotConflictHorizon, flags}, block 0 the vm page that
// holds heapBlk's bits, block 1 the heap page. flags are the vm bits being set
// (VISIBILITYMAP_ALL_VISIBLE, | ALL_FROZEN). Redo sets them and the heap
// page's PD_ALL_VISIBLE (replayDecodedXLogHeap2Visible, heap_xlog_visible).
func EncodeHeapVisiblePG(rel storage.RelFileNode, heapBlk storage.BlockNumber, snapshotConflictHorizon storage.TransactionID, flags uint8) ([]byte, error) {
	heapRel := rel
	heapRel.Fork = storage.MainFork
	vmRel := heapRel
	vmRel.Fork = storage.VisibilityMapFork
	mainData := make([]byte, sizeOfXLogHeapVisibleData)
	binary.LittleEndian.PutUint32(mainData[0:4], uint32(snapshotConflictHorizon))
	mainData[4] = flags
	if catalogRelForLogical(heapRel) {
		mainData[4] |= xlogVisibilitymapXLogCatalogRel
	}
	return framedAssemble(RmgrHeap2, xlogHeap2Visible, 0, mainData, []BlockRef{
		{ID: 0, Rel: vmRel, Block: storage.VMBlockForHeapBlock(heapBlk)},
		{ID: 1, Rel: heapRel, Block: heapBlk},
	})
}

// sizeOfXlEndOfRecovery is sizeof(xl_end_of_recovery) (access/xlog_internal.h):
// end_time TimestampTz(8) + ThisTimeLineID(4) + PrevTimeLineID(4) +
// wal_level int(4), padded to the struct's 8-byte alignment. PG registers
// the whole struct, padding included.
const sizeOfXlEndOfRecovery = 24

// EncodeEndOfRecoveryPG builds the RM_XLOG XLOG_END_OF_RECOVERY record a
// promotion writes as the first record of its new timeline
// (CreateEndOfRecoveryRecord, xlog.c). endTime is a PG TimestampTz
// (microseconds since 2000-01-01 UTC); walLevel is the wal_level enum
// (minimal 0, replica 1, logical 2). Replay checks thisTLI against the
// timeline it is replaying (xlog_redo).
func EncodeEndOfRecoveryPG(endTime int64, thisTLI, prevTLI uint32, walLevel int32) ([]byte, error) {
	mainData := make([]byte, sizeOfXlEndOfRecovery)
	le := binary.LittleEndian
	le.PutUint64(mainData[0:8], uint64(endTime))
	le.PutUint32(mainData[8:12], thisTLI)
	le.PutUint32(mainData[12:16], prevTLI)
	le.PutUint32(mainData[16:20], uint32(walLevel))
	return framedAssemble(RmgrXLog, xlogXLogEndOfRecovery, 0, mainData, nil)
}

// DecodeEndOfRecovery parses an XLOG_END_OF_RECOVERY main-data body — the
// decode sibling of EncodeEndOfRecoveryPG.
func DecodeEndOfRecovery(mainData []byte) (endTime int64, thisTLI, prevTLI uint32, walLevel int32, err error) {
	if len(mainData) < 20 {
		err = fmt.Errorf("wal: xl_end_of_recovery main-data len %d (want %d)", len(mainData), sizeOfXlEndOfRecovery)
		return
	}
	le := binary.LittleEndian
	return int64(le.Uint64(mainData[0:8])), le.Uint32(mainData[8:12]), le.Uint32(mainData[12:16]), int32(le.Uint32(mainData[16:20])), nil
}

// PGTimestampTz returns t as a PG TimestampTz: microseconds since
// 2000-01-01 UTC.
func PGTimestampTz(t time.Time) int64 {
	return t.Sub(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).Microseconds()
}

// minSizeOfXlRunningXacts is offsetof(xl_running_xacts, xids) in PG18
// (storage/standbydefs.h): xcnt(4) + subxcnt(4) + subxid_overflow(1+3 pad) +
// nextXid(4) + oldestRunningXid(4) + latestCompletedXid(4).
const minSizeOfXlRunningXacts = 24

// EncodeRunningXactsPG builds a PostgreSQL RM_STANDBY XLOG_RUNNING_XACTS record
// (upstream LogCurrentRunningXacts, storage/standby.c) — the running-transaction
// snapshot a hot-standby PG needs to reach STANDBY_SNAPSHOT_READY after an
// ONLINE checkpoint. xids are goopg's running TOP-LEVEL xids (mvcc snapshot
// InProgress — one xid per proc slot; sub-xids live in pg_subtrans, never in
// slots), so subxcnt is always 0. subxid_overflow is stamped true whenever any
// xact is running: goopg cannot cheaply prove those xacts hold no live sub-xids,
// and overflow=true is the PG-legal conservative encoding (the standby falls
// back to pg_subtrans-era tracking until the snapshot xacts drain). An idle
// snapshot (no xids) is exact: overflow=false, oldestRunning = nextXid,
// latestCompleted = nextXid-1 — the standby becomes snapshot-ready immediately,
// which is the pg_basebackup/failover fast path.
func EncodeRunningXactsPG(nextXid, oldestRunning, latestCompleted uint32, xids []uint32) ([]byte, error) {
	mainData := make([]byte, minSizeOfXlRunningXacts+4*len(xids))
	le := binary.LittleEndian
	le.PutUint32(mainData[0:4], uint32(len(xids))) // xcnt
	le.PutUint32(mainData[4:8], 0)                 // subxcnt
	if len(xids) > 0 {
		mainData[8] = 1 // subxid_overflow (conservative; see doc comment)
	}
	le.PutUint32(mainData[12:16], nextXid)
	le.PutUint32(mainData[16:20], oldestRunning)
	le.PutUint32(mainData[20:24], latestCompleted)
	for i, xid := range xids {
		le.PutUint32(mainData[minSizeOfXlRunningXacts+4*i:], xid)
	}
	return framedAssemble(RmgrStandby, xlogStandbyRunningXacts, 0, mainData, nil)
}

// StandbyLock is one xl_standby_lock: the AccessExclusiveLock a transaction
// took on a relation (standbydefs.h).
type StandbyLock struct {
	Xid    uint32
	DbOid  uint32
	RelOid uint32
}

// EncodeStandbyLockPG builds XLOG_STANDBY_LOCK (LogAccessExclusiveLocks,
// standby.c): xl_standby_locks {int nlocks; xl_standby_lock locks[]}, each
// {xid, dbOid, relOid}. The header names xid, the transaction that took the
// locks (XLogInsert's GetCurrentTransactionIdIfAny). A standby replays it by
// taking the same AccessExclusiveLocks for that transaction, which is what
// makes a standby session holding a conflicting lock a recovery conflict.
// M0149-0031a.
func EncodeStandbyLockPG(xid uint32, locks []StandbyLock) ([]byte, error) {
	le := binary.LittleEndian
	mainData := le.AppendUint32(nil, uint32(int32(len(locks))))
	for _, l := range locks {
		mainData = le.AppendUint32(mainData, l.Xid)
		mainData = le.AppendUint32(mainData, l.DbOid)
		mainData = le.AppendUint32(mainData, l.RelOid)
	}
	return framedAssemble(RmgrStandby, xlogStandbyLock, xid, mainData, nil)
}

// DecodeStandbyLocks parses XLOG_STANDBY_LOCK's xl_standby_locks main data
// (EncodeStandbyLockPG's inverse). M0149-0031a.
func DecodeStandbyLocks(mainData []byte) ([]StandbyLock, error) {
	le := binary.LittleEndian
	if len(mainData) < 4 {
		return nil, fmt.Errorf("wal: xl_standby_locks main-data len %d (want >= 4)", len(mainData))
	}
	n := int32(le.Uint32(mainData))
	if n < 0 || len(mainData) < 4+12*int(n) {
		return nil, fmt.Errorf("wal: xl_standby_locks nlocks %d does not fit main-data len %d", n, len(mainData))
	}
	out := make([]StandbyLock, n)
	for i := range out {
		b := mainData[4+12*i:]
		out[i] = StandbyLock{Xid: le.Uint32(b), DbOid: le.Uint32(b[4:]), RelOid: le.Uint32(b[8:])}
	}
	return out, nil
}

// EncodeXLogNextOidPG builds the pre-assembled envelope for an XLOG_NEXTOID
// record carrying nextOID — the encode sibling of DecodeXLogNextOid.
//
// goopg does not emit XLOG_NEXTOID in normal operation: it allocates OIDs one
// at a time from the in-memory catalog and republishes the counter at every
// checkpoint, where PG pre-allocates blocks of VAR_OID_PREFETCH and must
// therefore log each block's ceiling. The encoder exists so the decode/replay
// path can be exercised against bytes produced by goopg's own real framing
// rather than a hand-built buffer, keeping the encode↔decode pair honest.
func EncodeXLogNextOidPG(nextOID uint32) ([]byte, error) {
	mainData := make([]byte, 4)
	binary.LittleEndian.PutUint32(mainData, nextOID)
	return framedAssemble(RmgrXLog, xlogXLogNextOid, 0, mainData, nil)
}

// DecodeXLogNextOid parses an XLOG_NEXTOID main-data body — a bare Oid
// (uint32), which is upstream's whole record: XLogPutNextOid writes
// `XLogRegisterData(&nextOid, sizeof(Oid))` (xlog.c:8114-8138) and xlog_redo
// reads it back with a single memcpy (xlog.c:8292-8308).
//
// M0131-S21a. Used by the initdb OID-recovery scan, not by the physical replay
// pass — replayDecodedXLogRecord has a *storage.Manager and no catalog handle,
// the same split that already routes CLOG_TRUNCATE through DecodeXLogClogTruncate.
func DecodeXLogNextOid(mainData []byte) (uint32, error) {
	if len(mainData) < 4 {
		return 0, fmt.Errorf("wal: XLOG_NEXTOID main-data len %d (want 4)", len(mainData))
	}
	return binary.LittleEndian.Uint32(mainData[0:4]), nil
}

// DecodeXLogClogTruncate parses a PG xl_clog_truncate main-data body into its
// three fields. Used by the initdb clog-recovery scan to re-apply the truncation.
func DecodeXLogClogTruncate(mainData []byte) (pageno int64, oldestXact storage.TransactionID, oldestXactDb uint32, err error) {
	if len(mainData) < 16 {
		err = fmt.Errorf("wal: xl_clog_truncate main-data len %d (want 16)", len(mainData))
		return
	}
	pageno = int64(binary.LittleEndian.Uint64(mainData[0:8]))
	oldestXact = storage.TransactionID(binary.LittleEndian.Uint32(mainData[8:12]))
	oldestXactDb = binary.LittleEndian.Uint32(mainData[12:16])
	return
}

// DecodeXLogClogZeroPage parses a PG xl_clog_zeropage main-data body: a bare
// int64 pageno (WriteZeroPageXlogRec, clog.c:1073-1078 — `XLogRegisterData(&pageno,
// sizeof(pageno))`). Unlike CLOG_TRUNCATE, ZEROPAGE needs no catalog handle to
// re-apply (it is pure page-zeroing on a fixed segment path), so it is decoded
// and replayed directly in the physical pass — see
// replayDecodedXLogClogZeroPage (recovery.go).
func DecodeXLogClogZeroPage(mainData []byte) (pageno int64, err error) {
	if len(mainData) < 8 {
		err = fmt.Errorf("wal: xl_clog_zeropage main-data len %d (want 8)", len(mainData))
		return
	}
	pageno = int64(binary.LittleEndian.Uint64(mainData[0:8]))
	return
}

// EncodeXLogFPWChangePG builds the pre-assembled envelope for an
// XLOG_FPW_CHANGE record (parity bundle D-3): opcode xlogXLogFPWChange (0x80,
// already decoded benignly at pg_xlog_decode.go:209) with a one-byte payload
// carrying the new full_page_writes state. Upstream emits this on every
// runtime toggle so standbys/backup tooling can detect FPW-disabled spans
// (xlog.c:8253-8259).
//
// The bool is the record's MAIN DATA (UpdateFullPageWrites:
// `XLogRegisterData(&fullPageWrites, sizeof(bool))`), so the assembled body
// is XLR_BLOCK_ID_DATA_SHORT + length 1 + the byte — a 27-byte record.
// Framing the bare byte as an already-assembled body wrote a 25-byte record
// that neither pg_waldump nor goopg's own decoder accepts; a standby restored
// from a base backup of a full_page_writes=off primary stopped at it
// (M0149-0029d).
func EncodeXLogFPWChangePG(fpw bool) ([]byte, error) {
	mainData := []byte{0}
	if fpw {
		mainData[0] = 1
	}
	return framedAssemble(RmgrXLog, xlogXLogFPWChange, 0, mainData, nil)
}

// sizeofSharedInvalidationMessage is sizeof(SharedInvalidationMessage).
const sizeofSharedInvalidationMessage = 16

// EncodeXactInvalidationsPG builds PG's XLOG_XACT_INVALIDATIONS record
// (LogLogicalInvalidations, wal_level = logical): xl_xact_invals {int nmsgs;
// SharedInvalidationMessage msgs[]} with one SharedInvalRelcacheMsg {id = -2,
// dbId, relId} per relation, and xid in the record header. Logical decoding
// marks the transaction as having catalog changes from it
// (ReorderBufferXidSetCatalogChanges), so a decoder's historic snapshot sees
// the catalog rows the transaction wrote. M0149-0036.
func EncodeXactInvalidationsPG(xid storage.TransactionID, dbOID uint32, relOIDs []uint32) ([]byte, error) {
	main := make([]byte, 4+sizeofSharedInvalidationMessage*len(relOIDs))
	le := binary.LittleEndian
	le.PutUint32(main[0:4], uint32(int32(len(relOIDs))))
	for i, rel := range relOIDs {
		m := main[4+i*sizeofSharedInvalidationMessage:]
		m[0] = uint8(0xFE) // sharedInvalRelcacheID (-2) as int8
		le.PutUint32(m[4:8], dbOID)
		le.PutUint32(m[8:12], rel)
	}
	return framedAssemble(RmgrXact, xlogXactInvalidations, uint32(xid), main, nil)
}

// EncodeHeapInplacePG is the record of heap_inplace_update_and_unlock: the tuple
// at off gets data as its columns. There are no invalidation messages, so redo
// does not use the database and the tablespace.
func EncodeHeapInplacePG(rel storage.RelFileNode, blk storage.BlockNumber, off uint16, data []byte, image ...storage.Page) ([]byte, error) {
	main := make([]byte, sizeOfHeapInplace)
	binary.LittleEndian.PutUint16(main, off)
	return framedAssemble(RmgrHeap, xlogHeapInplace, 0, main, withFullPageImage([]BlockRef{{ID: 0, Rel: rel, Block: blk, Data: data}}, image))
}

// sizeOfHeapInplace is MinSizeOfHeapInplace: offnum, dbId, tsId,
// relcacheInitFileInval and nmsgs.
const sizeOfHeapInplace = 20

// withFullPageImage attaches the full-page images a change record must carry:
// XLogRecordAssemble's needs_backup case for REGBUF_STANDARD buffers. images
// is indexed by block reference; a nil or missing entry means no image. The
// block's data is dropped (only REGBUF_KEEP_DATA keeps it, attachTupleImage)
// and the image is flagged BKPIMAGE_APPLY, so redo restores it instead of
// running the change — while the record keeps its rmgr, info and main data,
// which is what a standby's conflict handling reads (snapshotConflictHorizon,
// XLHP_CLEANUP_LOCK). M0149-0031f.
func withFullPageImage(blocks []BlockRef, images []storage.Page) []BlockRef {
	for i := range blocks {
		b := &blocks[i]
		if int(b.ID) >= len(images) || images[b.ID] == nil {
			continue
		}
		b.Data = nil
		b.Image = &FullPageImage{Page: images[b.ID], Apply: true}
	}
	return blocks
}
