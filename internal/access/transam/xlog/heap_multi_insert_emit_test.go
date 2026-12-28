package xlog

import (
	"bytes"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

func emittedTuples(t *testing.T, xid storage.TransactionID, n int) [][]byte {
	t.Helper()
	out := make([][]byte, n)
	for i := range out {
		tup := storage.HeapTuple{
			Header: storage.HeapTupleHeader{Xmin: xid, Infomask: storage.HeapXmaxInvalid, Hoff: 24},
			Data:   bytes.Repeat([]byte{byte('a' + i%26)}, 1+i%4), // also odd lengths
		}
		tup.Header.SetNatts(1)
		raw, err := tup.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		out[i] = raw
	}
	return out
}

// TestHeapMultiInsertRecord reads back what the encoder writes: with and
// without the offsets, with more than 255 bytes of main data, and with line
// pointers that are used again.
func TestHeapMultiInsertRecord(t *testing.T) {
	const xid = 777
	rel := storage.RelFileNode{DBOid: 5, RelOid: 20000}
	SetWALLevelLogical(true)
	defer SetWALLevelLogical(false)
	for _, tc := range []struct {
		name       string
		offsets    []uint16
		init, last bool
		vis        bool
		image      bool
	}{
		{name: "empty page", offsets: []uint16{1, 2, 3}, init: true, last: true},
		{name: "used lines", offsets: []uint16{2, 5, 9, 10}, vis: true},
		{name: "image", offsets: []uint16{4, 5}, last: true, image: true},
		{name: "many", offsets: func() (o []uint16) {
			for i := uint16(3); i < 203; i++ {
				o = append(o, i)
			}
			return
		}()},
	} {
		tuples := emittedTuples(t, xid, len(tc.offsets))
		var images []storage.Page
		if tc.image {
			page := make(storage.Page, storage.BlockSize)
			if err := storage.InitPage(page); err != nil {
				t.Fatal(err)
			}
			images = append(images, page)
		}
		payload, err := EncodeHeapMultiInsertPG(rel, 7, tc.offsets, tuples, tc.init, tc.last, tc.vis, images...)
		if err != nil {
			t.Fatal(err)
		}
		rec := decodeFramed(t, payload, 100).XLog
		if h := rec.Header; h.Rmid != RmgrHeap2 || h.Info&^xlogHeapInit != xlogHeap2MultiInsert || (h.Info&xlogHeapInit != 0) != tc.init || h.XID != xid {
			t.Fatalf("%s: %+v", tc.name, h)
		}
		flags, offsets, err := decodeXLogHeapMultiInsertMainData(rec.MainData, tc.init)
		if err != nil {
			t.Fatal(err)
		}
		want := xlhInsertContainsNewTuple
		if tc.last {
			want |= xlhInsertLastInMulti
		}
		if tc.vis {
			want |= xlogHeapInsertAllVisibleCleared
		}
		if flags != want {
			t.Errorf("%s: flags %#x, want %#x", tc.name, flags, want)
		}
		block, _ := xlogBlockRefByID(rec, 0)
		if block.HasImage != tc.image {
			t.Errorf("%s: image %v", tc.name, block.HasImage)
		}
		got, err := decodeXLogMultiInsertTuples(block.Data, len(offsets))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for i, at := range offsets {
			if at != tc.offsets[i] {
				t.Errorf("%s: offset %d is %d, want %d", tc.name, i, at, tc.offsets[i])
			}
			storage.PutItemPointer(tuples[i][12:18], storage.ItemPointer{Block: 7, Offset: at})
			if raw := buildTupleFromXLogHeapHeader(got[i].header, got[i].data, xid, 7, at); !bytes.Equal(raw, tuples[i]) {
				t.Errorf("%s: tuple %d is\n%x, want\n%x", tc.name, i, raw, tuples[i])
			}
		}
	}
	SetWALLevelLogical(false)
	payload, err := EncodeHeapMultiInsertPG(rel, 7, []uint16{1}, emittedTuples(t, xid, 1), true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if f := decodeFramed(t, payload, 100).XLog.MainData[0]; f != xlhInsertLastInMulti {
		t.Errorf("flags %#x of a table that is not decoded", f)
	}
}
