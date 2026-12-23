package storage

import (
	"encoding/binary"
	"testing"
)

func TestPageConvertCTIDs(t *testing.T) {
	const blk = 3
	p := make(Page, BlockSize)
	if err := InitPage(p); err != nil {
		t.Fatal(err)
	}
	oldForm := func(b BlockNumber) BlockNumber { return b<<16 | b>>16 }
	for i, tc := range []struct {
		xmax     TransactionID
		infomask uint16
		stored   BlockNumber // what the two halves say
		want     BlockNumber
	}{
		{100, 0, oldForm(blk), blk},
		{100, 0, oldForm(7), 7},
		{100, 0, blk, blk}, // converted before, or PostgreSQL's
		{100, 0, 7, 7},
		{100, 0, 0, 0},
		{100, 0, InvalidBlockNumber, InvalidBlockNumber},
		{101, 0, oldForm(7), oldForm(7)}, // settled
		{100, HeapXmaxInvalid, oldForm(7), oldForm(7)},
	} {
		slot, err := PageAddHeapTuple(p, HeapTuple{Header: HeapTupleHeader{Xmin: 50, Xmax: tc.xmax, Infomask: tc.infomask,
			CTID: ItemPointer{Block: tc.stored, Offset: 1}}, Data: []byte{1}})
		if err != nil || int(slot) != i+1 {
			t.Fatalf("slot %d, %v", slot, err)
		}
		defer func() {
			if tup, err := PageGetHeapTuple(p, slot); err != nil || tup.Header.CTID != (ItemPointer{Block: tc.want, Offset: 1}) {
				t.Errorf("tuple %d: %v %v, want block %d", slot, tup.Header.CTID, err, tc.want)
			}
		}()
	}
	matters := func(h HeapTupleHeader) bool { return h.Xmax == 100 }
	for _, want := range []int{2, 0} {
		if n, err := PageConvertCTIDs(p, blk, 10, matters); err != nil || n != want {
			t.Errorf("changed %d, %v; want %d", n, err, want)
		}
	}
}

// The halves of ip_blkid (block.h), as PostgreSQL reads them.
func TestPutItemPointer(t *testing.T) {
	b := make([]byte, 6)
	PutItemPointer(b, ItemPointer{Block: 0x12345678, Offset: 9})
	hi, lo, off := binary.LittleEndian.Uint16(b), binary.LittleEndian.Uint16(b[2:]), binary.LittleEndian.Uint16(b[4:])
	if hi != 0x1234 || lo != 0x5678 || off != 9 || ItemPointerAt(b) != (ItemPointer{Block: 0x12345678, Offset: 9}) {
		t.Errorf("bi_hi %#x bi_lo %#x posid %d", hi, lo, off)
	}
}
