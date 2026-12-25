package xlog

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/storage"
)

// imageTuple returns a marshalled heap tuple.
func imageTuple(t *testing.T, xid storage.TransactionID, data string) []byte {
	t.Helper()
	tup := storage.NewHeapTuple(xid, storage.InvalidTransactionID, []byte(data))
	b, err := tup.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeFramed(t *testing.T, framed []byte, endLSN uint64) Record {
	t.Helper()
	raw, _, err := encodeRecordXLog(framed, 0)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := decodeRecordXLogDetailed(raw)
	if err != nil {
		t.Fatal(err)
	}
	return Record{EndLSN: endLSN, XLog: dec.XLog, Payload: dec.Payload}
}

// tornFile writes a relation of n torn pages: the header has a later LSN than
// every record of the test, the second half is garbage.
func tornFile(t *testing.T, mgr *storage.Manager, dir string, rel storage.RelFileNode, n int) {
	t.Helper()
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	storage.MustHeader(page).SetLSN(100000)
	for range n {
		if _, err := mgr.Extend(rel, page); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, mgr.RelPath(rel)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range n {
		if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, storage.BlockSize/2), int64(i)*storage.BlockSize+storage.BlockSize/2); err != nil {
			t.Fatal(err)
		}
	}
}

// TestChangeRecordImageRestoresTornPages: every change record that carries the
// images of its pages restores them all over torn pages, whichever block they
// are, with and without checksums.
func TestChangeRecordImageRestoresTornPages(t *testing.T) {
	rel := storage.RelFileNode{DBOid: 1, RelOid: 17500, Fork: storage.MainFork}
	const end = 5000
	image := func(b byte) storage.Page {
		p := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(p); err != nil {
			t.Fatal(err)
		}
		if _, err := storage.PageAddItemRaw(p, bytes.Repeat([]byte{b}, 64)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bt := func(level uint32, prev, next storage.BlockNumber) storage.Page {
		p := make(storage.Page, storage.BlockSize)
		if err := nbtree.InitPGBTPage(p); err != nil {
			t.Fatal(err)
		}
		op := nbtree.ReadPGOpaque(p)
		op.Level, op.Prev, op.Next = level, prev, next
		nbtree.WritePGOpaque(p, op)
		return p
	}
	meta := make(storage.Page, storage.BlockSize)
	if err := nbtree.InitPGMetaPage(meta, 0, 1, true); err != nil {
		t.Fatal(err)
	}
	tup := imageTuple(t, 90, "row")
	a, b, none := image(1), image(2), storage.Page(nil)
	for _, tc := range []struct {
		name   string
		want   map[storage.BlockNumber]storage.Page
		encode func() ([]byte, error)
	}{
		{"insert", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeHeapInsertPGVis(rel, 1, 1, tup, false, false, a)
		}},
		{"delete", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeHeapDeletePGVis(rel, 1, 1, xmaxOf(90), nil, false, a)
		}},
		{"hot update", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeHeapHotUpdatePGOld(rel, 1, 1, 2, xmaxOf(90), tup, nil, false, a)
		}},
		{"update on one page", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeHeapUpdatePGVis(rel, 1, 1, 1, 2, 90, tup, false, false, false, a)
		}},
		{"update to another page", map[storage.BlockNumber]storage.Page{2: a, 1: b}, func() ([]byte, error) {
			return EncodeHeapUpdatePGVis(rel, 1, 1, 2, 1, 90, tup, false, false, false, a, b)
		}},
		{"lock", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeHeapLockPG(rel, 1, 1, storage.TupleXmax{Xid: 90, Xmax: 90, Infomask: storage.HeapXmaxLockOnly | storage.HeapXmaxExclLock}, false, a)
		}},
		{"btree insert", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeBtreeInsertPG(rel, 1, 1, 0, []byte("0123456789abcdef"), a)
		}},
		{"btree insert upper", map[storage.BlockNumber]storage.Page{1: a, 2: b}, func() ([]byte, error) {
			return EncodeBtreeInsertUpperPG(rel, 1, 1, []byte("0123456789abcdef"), 2, a, b)
		}},
		{"btree vacuum", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) {
			return EncodeBtreeVacuumPG(rel, 1, nil, a, []uint16{1}, nil, a)
		}},
		{"btree new root", map[storage.BlockNumber]storage.Page{2: b}, func() ([]byte, error) {
			return EncodeBtreeNewRootPG(rel, 1, bt(1, 0, 0), 2, 0, meta, none, b, none)
		}},
		{"btree half-dead", map[storage.BlockNumber]storage.Page{2: b}, func() ([]byte, error) {
			return EncodeBtreeMarkPageHalfDeadPG(rel, 1, bt(0, 0, 3), 2, 1, storage.InvalidBlockNumber, none, b)
		}},
		{"btree unlink", map[storage.BlockNumber]storage.Page{2: a, 3: b}, func() ([]byte, error) {
			return EncodeBtreeUnlinkPagePG(BtreeUnlinkPagePGRequest{Rel: rel, TargetBlk: 1, TargetPage: bt(0, 2, 3),
				LeafBlk: 1, MetaBlk: storage.InvalidBlockNumber, Images: []storage.Page{none, a, b}})
		}},
		{"hint", map[storage.BlockNumber]storage.Page{1: a}, func() ([]byte, error) { return EncodeHintImagePG(rel, 1, a) }},
	} {
		for _, checksums := range []bool{true, false} {
			dir := t.TempDir()
			mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir, ChecksumsEnabled: checksums})
			tornFile(t, mgr, dir, rel, 4)
			framed, err := tc.encode()
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := ApplyRecord(mgr, decodeFramed(t, framed, end)); err != nil {
				t.Errorf("%s, checksums %v: %v", tc.name, checksums, err)
			}
			got := make(storage.Page, storage.BlockSize)
			for blk, want := range tc.want {
				if err := mgr.ReadBlock(rel, blk, got); err != nil {
					t.Errorf("%s, checksums %v, block %d: %v", tc.name, checksums, blk, err)
				} else if lsn := storage.MustHeader(got).LSN(); lsn != end || !bytes.Equal(got[24:], want[24:]) {
					t.Errorf("%s, checksums %v, block %d: not the image (LSN %d)", tc.name, checksums, blk, lsn)
				}
			}
			mgr.Close()
		}
	}
}

// TestCrossPageUpdateImageOfOnePage: when only the new version's page has an
// image, redo must still stamp the old version on the other page.
func TestCrossPageUpdateImageOfOnePage(t *testing.T) {
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir(), ChecksumsEnabled: true})
	defer mgr.Close()
	rel := storage.RelFileNode{DBOid: 1, RelOid: 17501, Fork: storage.MainFork}
	applyPGRecord(t, mgr, mustFrame(EncodeHeapInsertPG(rel, 0, 1, imageTuple(t, 80, "old"), true)), 100)
	img := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(img); err != nil {
		t.Fatal(err)
	}
	applyPGRecord(t, mgr, mustFrame(EncodeHeapUpdatePGVis(rel, 0, 1, 1, 1, 90, imageTuple(t, 90, "new"), false, false, false, img)), 200)
	page := make(storage.Page, storage.BlockSize)
	if err := mgr.ReadBlock(rel, 0, page); err != nil {
		t.Fatal(err)
	}
	old, err := storage.PageGetHeapTuple(page, 1)
	if err != nil {
		t.Fatal(err)
	}
	if old.Header.Xmax != 90 || old.Header.CTID != (storage.ItemPointer{Block: 1, Offset: 1}) || storage.MustHeader(page).LSN() != 200 {
		t.Errorf("old version: xmax %d, ctid %v, page LSN %d", old.Header.Xmax, old.Header.CTID, storage.MustHeader(page).LSN())
	}
}

func mustFrame(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// TestImageKeepsTupleForLogicalDecoding pins REGBUF_KEEP_DATA: beside an image
// the new tuple stays in the record only at wal_level logical and not for a
// catalog; without it the record says so and is no change to decoding.
func TestImageKeepsTupleForLogicalDecoding(t *testing.T) {
	defer SetWALLevelLogical(false)
	img := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(img); err != nil {
		t.Fatal(err)
	}
	tup := imageTuple(t, 90, "row")
	for _, tc := range []struct {
		logical bool
		oid     uint32
		kept    bool
	}{{true, 17502, true}, {false, 17502, false}, {true, 1259, false}} {
		SetWALLevelLogical(tc.logical)
		rel := storage.RelFileNode{DBOid: 1, RelOid: tc.oid}
		for name, framed := range map[string][]byte{
			"insert":     mustFrame(EncodeHeapInsertPGVis(rel, 1, 1, tup, false, false, img)),
			"hot update": mustFrame(EncodeHeapHotUpdatePGOld(rel, 1, 1, 2, xmaxOf(90), tup, nil, false, img)),
		} {
			rec := decodeFramed(t, framed, 100)
			if kept := len(rec.XLog.Blocks[0].Data) > 0; kept != tc.kept || !rec.XLog.Blocks[0].HasImage {
				t.Errorf("%s of %d, logical %v: tuple kept %v, image %v", name, tc.oid, tc.logical, kept, rec.XLog.Blocks[0].HasImage)
			}
			p := &recordingPlugin{}
			d := NewDecoder(p)
			if err := Classify(d, rec); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if err := Classify(d, Record{Payload: EncodeXactCommit(90), EndLSN: 200}); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			// The transaction goes out in either case (SnapBuildProcessChange).
			want := "Begin Commit"
			if tc.kept {
				want = "Begin Change Commit"
			}
			if got := strings.Join(p.calls, " "); got != want {
				t.Errorf("%s of %d, logical %v: %s, want %s", name, tc.oid, tc.logical, got, want)
			}
		}
	}
}

// TestReplayOldWALOverTornPage: older goopg versions wrote the first change of
// a page before its image. Replay takes the image early when the page is torn —
// but only an image: a torn page that the WAL does not replace is an error.
func TestReplayOldWALOverTornPage(t *testing.T) {
	rel := storage.RelFileNode{DBOid: 1, RelOid: 17503, Fork: storage.MainFork}
	img := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(img); err != nil {
		t.Fatal(err)
	}
	change := decodeFramed(t, mustFrame(EncodeHeapDeletePG(rel, 0, 1, 90, nil)), 200)
	other := decodeFramed(t, mustFrame(EncodeHeapInsertPG(rel, 1, 1, imageTuple(t, 90, "x"), true)), 250)
	image := decodeFramed(t, mustFrame(EncodePageImagePG(rel, 0, img)), 300)
	change2 := decodeFramed(t, mustFrame(EncodeHeapDeletePG(rel, 0, 1, 91, nil)), 280)
	for _, tc := range []struct {
		name string
		recs []Record
		ok   bool
	}{
		{"image after the change", []Record{change, other, image}, true},
		{"no image", []Record{change, other}, false},
		{"another change first", []Record{change, change2, image}, false},
	} {
		dir := t.TempDir()
		mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir, ChecksumsEnabled: true})
		tornFile(t, mgr, dir, rel, 2)
		_, err := ReplayRecords(mgr, tc.recs)
		var torn *storage.ChecksumError
		if tc.ok && err != nil || !tc.ok && !errors.As(err, &torn) {
			t.Errorf("%s: %v", tc.name, err)
		}
		mgr.Close()
	}
}

func xmaxOf(xid storage.TransactionID) storage.TupleXmax {
	return storage.TupleXmax{Xid: xid, Xmax: xid}
}
