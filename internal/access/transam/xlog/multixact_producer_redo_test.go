package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// A delete, an update or a lock whose xmax is a MultiXactId, and a move to another
// partition, give the same tuple again when the record is replayed.
func TestRedoOfProducedMultiXmax(t *testing.T) {
	const multi, writer = 7, 99
	stamped := func(t *testing.T, stamp func(storage.Page) error) (*storage.Manager, storage.RelFileNode, storage.Page) {
		t.Helper()
		mgr, rel := seedHeapTupleForRedo(t, 42, "row")
		page := make(storage.Page, storage.BlockSize)
		if err := mgr.ReadBlock(rel, 0, page); err != nil {
			t.Fatal(err)
		}
		if err := stamp(page); err != nil {
			t.Fatal(err)
		}
		return mgr, rel, page
	}
	const updater = storage.HeapXmaxIsMulti | storage.HeapXmaxKeyShrLock
	const lockers = updater | storage.HeapXmaxLockOnly
	for _, tc := range []struct {
		name  string
		slots []uint16
		stamp func(storage.Page) error
		log   func(rel storage.RelFileNode, page storage.Page, old storage.TupleXmax) ([]byte, error)
	}{
		{"delete", []uint16{1}, func(p storage.Page) error {
			return storage.PageSetHeapTupleXmaxMulti(p, 1, multi, updater, storage.HeapKeysUpdated)
		}, func(rel storage.RelFileNode, _ storage.Page, old storage.TupleXmax) ([]byte, error) {
			return EncodeHeapDeletePGVis(rel, 0, 1, old, nil, false)
		}},
		{"delete by a move to another partition", []uint16{1}, func(p storage.Page) error {
			return storage.PageSetHeapTupleMovedPartition(p, 1, writer)
		}, func(rel storage.RelFileNode, _ storage.Page, old storage.TupleXmax) ([]byte, error) {
			return EncodeHeapDeletePGVis(rel, 0, 1, old, nil, false)
		}},
		{"lock", []uint16{1}, func(p storage.Page) error {
			return storage.PageSetHeapTupleXmaxMulti(p, 1, multi, lockers, 0)
		}, func(rel storage.RelFileNode, _ storage.Page, old storage.TupleXmax) ([]byte, error) {
			return EncodeHeapLockPG(rel, 0, 1, old, false)
		}},
		{"hot update with the lockers on the new version", []uint16{1, 2}, func(p storage.Page) error {
			tup := storage.NewHeapTuple(writer, storage.InvalidTransactionID, []byte("new"))
			if _, err := storage.PageAddHeapTuple(p, tup); err != nil {
				return err
			}
			if err := storage.PageSetHeapTupleXmaxMulti(p, 2, multi+1, lockers, 0); err != nil {
				return err
			}
			return storage.PageStampHotOldTupleMulti(p, 1, multi, updater, 0, writer, 0, 2)
		}, func(rel storage.RelFileNode, p storage.Page, old storage.TupleXmax) ([]byte, error) {
			tup, err := storage.PageGetItemRaw(p, 2)
			if err != nil {
				return nil, err
			}
			return EncodeHeapHotUpdatePGOld(rel, 0, 1, 2, old, tup, nil, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, rel, page := stamped(t, tc.stamp)
			old, err := storage.PageTupleXmax(page, 1, writer)
			if err != nil {
				t.Fatal(err)
			}
			framed, err := tc.log(rel, page, old)
			if err != nil {
				t.Fatal(err)
			}
			applyPGRecord(t, mgr, framed, 200)
			for _, slot := range tc.slots {
				want, err := storage.PageGetHeapTuple(page, slot)
				if err != nil {
					t.Fatal(err)
				}
				_, got := readRedoTuple(t, mgr, rel, slot)
				if got.Header.Xmax != want.Header.Xmax ||
					storage.IsMovedToAnotherPartition(got.Header.CTID) != storage.IsMovedToAnotherPartition(want.Header.CTID) ||
					(got.Header.Infomask^want.Header.Infomask)&storage.HeapXmaxBits != 0 ||
					(got.Header.Infomask2^want.Header.Infomask2)&storage.HeapKeysUpdated != 0 {
					t.Errorf("slot %d: xmax %d infomask %#x %#x, want %d %#x %#x", slot, got.Header.Xmax, got.Header.Infomask,
						got.Header.Infomask2, want.Header.Xmax, want.Header.Infomask, want.Header.Infomask2)
				}
			}
		})
	}
}
