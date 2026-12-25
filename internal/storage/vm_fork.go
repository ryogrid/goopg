package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// VM fork page layout (mirrors PG visibilitymap.c).
//
// Each VM page is BlockSize bytes with a standard PageHeaderData. The
// visibility bits live in the page body starting at SizeOfPageHeaderData.
// PG uses 2 bits per heap page (ALL_VISIBLE + ALL_FROZEN); goopg tracks both
// since the vacuum probe-audit (ALL_FROZEN set by VACUUM freeze passes,
// cleared by DML alongside ALL_VISIBLE).
//
// Bits per byte: 4 pages per byte (2 bits each). Within a byte, the
// least-significant bits correspond to the earliest heap pages.

const (
	// VMBitsPerHeapPage is the number of VM bits per heap page.
	VMBitsPerHeapPage = 2
	// VMPagesPerByte is the number of heap pages tracked per byte in the VM.
	VMPagesPerByte = 8 / VMBitsPerHeapPage // 4
	// VMAllVisible is the mask for the ALL_VISIBLE bit (bit 0).
	VMAllVisible = 0x01
	// VMAllFrozen is the mask for the ALL_FROZEN bit (bit 1).
	VMAllFrozen = 0x02

	// vmDataOffset is where visibility data starts within a VM page.
	vmDataOffset = SizeOfPageHeaderData
	// vmDataSize is the number of bytes available for visibility data per page.
	vmDataSize = BlockSize - vmDataOffset
	// vmMaxHeapPagesPerPage is the max number of heap pages one VM page covers.
	vmMaxHeapPagesPerPage = vmDataSize * VMPagesPerByte
)

// buildVMPage builds a single VM page from per-heap-page bit masks
// (VMAllVisible | VMAllFrozen). Returns a BlockSize-byte slice with a valid
// page header.
func buildVMPage(masks []uint8) []byte {
	p := make([]byte, BlockSize)
	_ = InitPage(p)

	for i, mask := range masks {
		if mask == 0 {
			continue
		}
		byteIdx := i / VMPagesPerByte
		bitShift := (i % VMPagesPerByte) * VMBitsPerHeapPage
		if vmDataOffset+byteIdx < BlockSize {
			p[vmDataOffset+byteIdx] |= mask << bitShift
		}
	}

	return p
}

// parseVMPage reads visibility bits from a VM page. Returns per-heap-page
// bit masks (VMAllVisible | VMAllFrozen) indexed by heap page number.
func parseVMPage(p []byte) []uint8 {
	if len(p) != BlockSize {
		return nil
	}
	return appendVMPage(make([]uint8, 0, vmMaxHeapPagesPerPage), p)
}

// appendVMPage decodes one VM page's bits onto dst.
//
// review/260831 ST-8: ReadVMFork used to take a freshly allocated
// vmMaxHeapPagesPerPage slice per page and then append (copy) it into the
// result, so reading a fork allocated and copied twice per page. Appending
// straight into the caller's buffer removes both.
func appendVMPage(dst []uint8, p []byte) []uint8 {
	for i := 0; i < vmMaxHeapPagesPerPage; i++ {
		byteIdx := i / VMPagesPerByte
		bitShift := (i % VMPagesPerByte) * VMBitsPerHeapPage
		var m uint8
		if vmDataOffset+byteIdx < BlockSize {
			m = (p[vmDataOffset+byteIdx] >> bitShift) & (VMAllVisible | VMAllFrozen)
		}
		dst = append(dst, m)
	}
	return dst
}

// WriteVMFork writes a PG-compatible VM fork file for one relation.
// masks is indexed by heap block number holding VMAllVisible/VMAllFrozen
// bits.
func WriteVMFork(path string, masks []uint8) error {
	return writeForkFile(path, vmForkPages(masks), true, true)
}

func vmForkPages(masks []uint8) [][]byte {
	var pages [][]byte
	for i := 0; i < len(masks); i += vmMaxHeapPagesPerPage {
		pages = append(pages, buildVMPage(masks[i:min(i+vmMaxHeapPagesPerPage, len(masks))]))
	}
	return pages
}

// ReadVMFork reads a PG-compatible VM fork file and returns per-block bit
// masks indexed by heap block number. Returns nil if the file does not exist.
func ReadVMFork(path string) ([]uint8, error) {
	masks, _, err := readVMFork(path, false)
	return masks, err
}

// readVMFork is ReadVMFork; with verify a page that fails its checksum counts
// as all clear (vm_readbuf reads with RBM_ZERO_ON_ERROR). Such a page is one
// PostgreSQL's recovery found torn: it zeroes the buffer, and leaves the file
// alone, with bits that the recovery cleared. A page without a checksum was
// written by an older goopg and is taken as it is. torn says that there was one.
func readVMFork(path string, verify bool) (masks []uint8, torn bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("vm fork: read %q: %w", path, err)
	}
	if len(data) == 0 {
		return nil, false, nil
	}
	if len(data)%BlockSize != 0 {
		return nil, false, fmt.Errorf("vm fork: %q: size %d not a multiple of page size %d", path, len(data), BlockSize)
	}

	numPages := len(data) / BlockSize
	masks = make([]uint8, 0, numPages*vmMaxHeapPagesPerPage)
	for i := 0; i < numPages; i++ {
		pageOff := i * BlockSize
		page := data[pageOff : pageOff+BlockSize]
		if sum := MustHeader(page).Checksum(); verify && sum != 0 && sum != PageChecksum(page, BlockNumber(i)) {
			clear(page)
			torn = true
		}
		masks = appendVMPage(masks, page)
	}
	return masks, torn, nil
}

// DeleteVMFork removes the _vm fork file for a relation.
func DeleteVMFork(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("vm fork: remove %q: %w", path, err)
	}
	return nil
}

// VMSaveForks writes the VM forks that changed since the last save, and removes
// those of relations that DropRelation forgot: a TRUNCATE keeps the relfilenode,
// and a fork left behind would hand the relation's new rows the old bits at the
// next load.
//
// M0146-0063: it runs at every checkpoint, not only at shutdown, so the map is
// snapshotted under the lock and written outside it: an insert's ClearBlock
// must not wait for the forks' fsyncs. The snapshot is a state at or after the
// checkpoint's redo pointer; every later change is in the WAL replay applies
// to the files.
func (v *VisibilityMap) VMSaveForks(dataDir string) error {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	snap := make(map[vmKey][]uint8, len(v.dirty))
	for key := range v.dirty {
		snap[key] = append([]uint8(nil), v.pages[key]...)
	}
	v.dirty = nil
	v.mu.Unlock()

	// M0146-0063: redo reads these pages back through smgr, which verifies the
	// data-page checksum when the cluster has them. A cluster without checksums
	// ignores pd_checksum, so the pages are stamped either way.
	w := forkWriter{checksums: true, sync: !v.noSync.Load()}
	var err error
	for key, masks := range snap {
		path := RelForkPath(dataDir, RelFileNode{DBOid: key.DBOid, RelOid: key.RelOid, Fork: VisibilityMapFork})
		if err = w.write(path, vmForkPages(masks)); err != nil {
			break
		}
	}
	if err = errors.Join(err, w.flush()); err != nil {
		v.mu.Lock()
		for key := range snap {
			v.touchLocked(key)
		}
		v.mu.Unlock()
		return fmt.Errorf("vm: %w", err)
	}
	return nil
}

// DiscardVMForks removes every _vm fork file under dataDir (base/<db>/ and
// global/) and returns how many it removed.
//
// M0146-0063: goopg's map is not crash-safe. Its bits reach disk only from
// the clean-shutdown SaveVM, and no WAL record clears them, whereas PG's
// visibilitymap_clear is redone from every heap record carrying
// *_ALL_VISIBLE_CLEARED. After a crash the forks therefore describe the
// LAST CLEAN SHUTDOWN: a page modified since then can still read
// all-visible, and an index-only scan would return its deleted rows. The
// only safe map after crash recovery is an empty one: a cleared bit just
// means "check the heap". Removing the files, not merely skipping them,
// matters too: a later clean shutdown rewrites only the relations whose
// bits were set again, and a stale fork left beside them would be loaded on
// the following clean start.
func DiscardVMForks(dataDir string) (int, error) {
	removed := 0
	scanDir := func(dir string) error {
		files, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, file := range files {
			name := file.Name()
			if !strings.HasSuffix(name, "_vm") {
				continue
			}
			if _, err := parseUint32(name[:len(name)-3]); err != nil {
				continue
			}
			if err := DeleteVMFork(filepath.Join(dir, name)); err != nil {
				return err
			}
			removed++
		}
		return nil
	}
	baseDir := filepath.Join(dataDir, "base")
	if baseEntries, err := os.ReadDir(baseDir); err == nil {
		for _, entry := range baseEntries {
			if !entry.IsDir() {
				continue
			}
			if _, err := parseUint32(entry.Name()); err != nil {
				continue
			}
			if err := scanDir(filepath.Join(baseDir, entry.Name())); err != nil {
				return removed, err
			}
		}
	}
	if err := scanDir(filepath.Join(dataDir, "global")); err != nil {
		return removed, err
	}
	return removed, nil
}

// VMLoadForks scans dataDir for _vm fork files and loads them into the VM.
// verify is set for a cluster with data checksums (readVMFork).
func (v *VisibilityMap) VMLoadForks(dataDir string, verify bool) error {
	if v == nil {
		return nil
	}

	loaded, dirty := make(map[vmKey][]uint8), make(map[vmKey]bool)

	// Helper to scan a directory for _vm files.
	scanDir := func(dir string, dbOid uint32) error {
		files, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, file := range files {
			if !strings.HasSuffix(file.Name(), "_vm") {
				continue
			}
			relOidStr := file.Name()[:len(file.Name())-3] // strip "_vm"
			relOid, err := parseUint32(relOidStr)
			if err != nil {
				continue
			}
			path := filepath.Join(dir, file.Name())
			masks, torn, err := readVMFork(path, verify)
			if err != nil {
				return fmt.Errorf("vm: load %q: %w", path, err)
			}
			if masks != nil {
				key := vmKey{DBOid: dbOid, RelOid: relOid}
				loaded[key] = masks
				if torn {
					dirty[key] = true
				}
			}
		}
		return nil
	}

	// Scan base/ directories.
	baseDir := filepath.Join(dataDir, "base")
	if baseEntries, err := os.ReadDir(baseDir); err == nil {
		for _, entry := range baseEntries {
			if !entry.IsDir() {
				continue
			}
			dbOid, err := parseUint32(entry.Name())
			if err != nil {
				continue
			}
			dbDir := filepath.Join(baseDir, entry.Name())
			if err := scanDir(dbDir, dbOid); err != nil {
				return err
			}
		}
	}

	// Scan global/ for shared relations.
	globalDir := filepath.Join(dataDir, "global")
	if err := scanDir(globalDir, 0); err != nil {
		return err
	}

	v.mu.Lock()
	v.pages, v.dirty = loaded, dirty
	v.mu.Unlock()
	return nil
}
