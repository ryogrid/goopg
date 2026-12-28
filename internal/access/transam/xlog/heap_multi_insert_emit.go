package xlog

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/storage"
)

// xlhInsertLastInMulti is XLH_INSERT_LAST_IN_MULTI.
const xlhInsertLastInMulti uint8 = 1 << 1

// EncodeHeapMultiInsertPG builds the XLOG_HEAP2_MULTI_INSERT record of
// heap_multi_insert for tuples of one transaction that were added to a page
// together. initPage says that the page was empty; the record has no offsets
// then. replayDecodedXLogHeapMultiInsert reads it.
func EncodeHeapMultiInsertPG(rel storage.RelFileNode, blk storage.BlockNumber, offsets []uint16, tuples [][]byte, initPage, last, visCleared bool, images ...storage.Page) ([]byte, error) {
	if len(tuples) == 0 || len(offsets) != len(tuples) {
		return nil, fmt.Errorf("wal: heap-multi-insert of %d tuples with %d offsets", len(tuples), len(offsets))
	}
	size := 0
	for _, t := range tuples {
		if len(t) < storage.SizeOfHeapTupleHeaderData {
			return nil, fmt.Errorf("wal: heap-multi-insert tuple %d bytes < fixed header %d", len(t), storage.SizeOfHeapTupleHeaderData)
		}
		size += 1 + sizeOfXLogMultiInsertTuple + len(t) - storage.SizeOfHeapTupleHeaderData
	}
	xid := binary.LittleEndian.Uint32(tuples[0]) // t_xmin
	info, main := xlogHeap2MultiInsert, make([]byte, sizeOfXLogHeapMultiInsertData, sizeOfXLogHeapMultiInsertData+2*len(offsets))
	binary.LittleEndian.PutUint16(main[2:], uint16(len(tuples)))
	if initPage {
		info |= xlogHeapInit
	} else {
		for _, at := range offsets {
			main = binary.LittleEndian.AppendUint16(main, at)
		}
	}
	logical := logicallyLogged(rel) && !InsertIsNoLogical(rel, storage.TransactionID(xid))
	block := BlockRef{ID: 0, Rel: rel, Block: blk, WillInit: initPage}
	if attachTupleImage(&block, images, logical) {
		data := make([]byte, 0, size)
		for _, t := range tuples {
			if len(data)&1 != 0 {
				data = append(data, 0) // SHORTALIGN
			}
			data = binary.LittleEndian.AppendUint16(data, uint16(len(t)-storage.SizeOfHeapTupleHeaderData))
			data = append(data, t[18:23]...) // t_infomask2, t_infomask, t_hoff
			data = append(data, t[storage.SizeOfHeapTupleHeaderData:]...)
		}
		block.Data = data
	}
	if logical {
		main[0] |= xlhInsertContainsNewTuple
	}
	if visCleared {
		main[0] |= xlogHeapInsertAllVisibleCleared
	}
	if last {
		main[0] |= xlhInsertLastInMulti
	}
	return framedAssemble(RmgrHeap2, info, xid, main, []BlockRef{block})
}
