package xlog

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestRedoReplacesTornPage: a crash in the middle of a page's write leaves the
// new header, with the new LSN, over old contents. A full-page image, and a
// record that initialises the page, must replace such a page without reading it
// (XLogReadBufferForRedoExtended, RBM_ZERO_AND_LOCK). A visibility map page that
// cannot be read counts as clear.
func TestRedoReplacesTornPage(t *testing.T) {
	const lsn = storage.LSN(200)
	for _, checksums := range []bool{true, false} {
		dir := t.TempDir()
		mgr := storage.NewManager(storage.ManagerConfig{DataDir: dir, ChecksumsEnabled: checksums})
		defer mgr.Close()
		torn := func(rel storage.RelFileNode) {
			t.Helper()
			page := make(storage.Page, storage.BlockSize)
			if err := storage.InitPage(page); err != nil {
				t.Fatal(err)
			}
			storage.MustHeader(page).SetLSN(lsn + 100)
			if _, err := mgr.Extend(rel, page); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(filepath.Join(dir, mgr.RelPath(rel)), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt(bytes.Repeat([]byte{0x5a}, storage.BlockSize/2), storage.BlockSize/2); err != nil {
				t.Fatal(err)
			}
		}
		check := func(name string, rel storage.RelFileNode, err error) {
			t.Helper()
			page := make(storage.Page, storage.BlockSize)
			if err == nil {
				err = mgr.ReadBlock(rel, 0, page)
			}
			if err != nil {
				t.Errorf("%s, checksums %v: %v", name, checksums, err)
			} else if bytes.IndexByte(page, 0x5a) >= 0 || storage.MustHeader(page).LSN() != lsn {
				t.Errorf("%s, checksums %v: the torn page is still there", name, checksums)
			}
		}
		rel := func(oid uint32) storage.RelFileNode {
			return storage.RelFileNode{DBOid: 1, RelOid: oid, Fork: storage.MainFork}
		}

		image := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(image); err != nil {
			t.Fatal(err)
		}
		torn(rel(5501))
		check("image", rel(5501), restoreDecodedXLogBlockImage(mgr, XLogBlockRef{Rel: rel(5501), Image: image}, lsn))

		torn(rel(5502))
		check("btree page initialised", rel(5502),
			replayInitedXLogBlock(mgr, XLogBlockRef{Rel: rel(5502), WillInit: true}, lsn, storage.InitPage))

		torn(rel(5503))
		page, skip, err := redoHeapPageForBlock(mgr, XLogBlockRef{Rel: rel(5503)}, lsn, true)
		if err != nil || skip {
			t.Errorf("heap page initialised, checksums %v: skip %v, %v", checksums, skip, err)
		} else {
			storage.MustHeader(page).SetLSN(lsn)
			check("heap page initialised", rel(5503), mgr.WriteBlock(rel(5503), 0, page))
		}

		if checksums {
			vm := rel(5504)
			vm.Fork = storage.VisibilityMapFork
			torn(vm)
			if err := redoClearVMBitsForHeapBlock(mgr, rel(5504), 0, storage.VMAllVisible|storage.VMAllFrozen); err != nil {
				t.Errorf("visibility map: %v", err)
			}
			vm.RelOid = 5505
			torn(vm)
			page, skip, err := redoVMPageForBlock(mgr, XLogBlockRef{Rel: vm}, lsn)
			if err != nil || skip || storage.MustHeader(page).LSN() != 0 {
				t.Errorf("visibility map, bits set: skip %v, %v", skip, err)
			}
		}
	}
}
