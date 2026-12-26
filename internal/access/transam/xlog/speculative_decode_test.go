package xlog

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// A speculative insertion that its transaction took back (XLH_DELETE_IS_SUPER) is
// no change, and neither is its deletion. The other rows of the page stay.
func TestDecodeSpeculativeAbort(t *testing.T) {
	const xid = storage.TransactionID(77)
	rel := storage.RelFileNode{DBOid: 5, RelOid: 16400}
	var lsn uint64
	plugin := newCapturePlugin()
	d := NewDecoder(plugin)
	classify := func(framed []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		record, _, err := encodeRecordXLog(framed, 0)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := decodeRecordXLogDetailed(record)
		if err != nil {
			t.Fatal(err)
		}
		lsn += 100
		if err := Classify(d, Record{EndLSN: lsn, XLog: dec.XLog, Payload: dec.Payload}); err != nil {
			t.Fatal(err)
		}
	}
	tup, err := storage.NewHeapTuple(xid, 0, []byte("row")).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	classify(EncodeHeapInsertPG(rel, 3, 1, tup, false))
	classify(EncodeHeapInsertPG(rel, 3, 2, tup, false))
	super := make([]byte, sizeOfXLogHeapDeleteData)
	binary.LittleEndian.PutUint32(super, uint32(xid))
	binary.LittleEndian.PutUint16(super[4:], 2)
	super[7] = xlhDeleteIsSuper
	classify(framedAssemble(RmgrHeap, xlogHeapDelete, uint32(xid), super, []BlockRef{{ID: 0, Rel: rel, Block: 3}}))
	classify(EncodeXactCommitPG(xid, false))
	if want := []string{"Begin", "Change", "Commit"}; !slices.Equal(plugin.cs, want) {
		t.Errorf("decoded %v, want %v", plugin.cs, want)
	}
	if d.buf.size != 0 {
		t.Errorf("%d bytes left in the buffer", d.buf.size)
	}
}
