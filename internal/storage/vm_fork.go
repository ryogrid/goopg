package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goopg/goopg/internal/common/fileperm"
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
//
// The file is written atomically (temp + rename) to path.
func WriteVMFork(path string, masks []uint8) error {
	if err := os.MkdirAll(filepath.Dir(path), fileperm.Dir()); err != nil {
		return fmt.Errorf("vm fork: mkdir: %w", err)
	}

	// Build VM pages.
	numPages := (len(masks) + vmMaxHeapPagesPerPage - 1) / vmMaxHeapPagesPerPage
	if numPages == 0 && len(masks) > 0 {
		numPages = 1
	}

	pages := make([][]byte, 0, numPages)
	for i := 0; i < len(masks); i += vmMaxHeapPagesPerPage {
		end := i + vmMaxHeapPagesPerPage
		if end > len(masks) {
			end = len(masks)
		}
		pages = append(pages, buildVMPage(masks[i:end]))
	}

	if len(pages) == 0 {
		// Write at least one page for an empty VM (PG expects fork to be
		// non-empty if it exists — but we shouldn't write empty files).
		return nil
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("vm fork: tempfile: %w", err)
	}
	tmpName := tmp.Name()
	// CreateTemp makes the file 0600; give it pg_file_create_mode.
	if err := tmp.Chmod(fileperm.File()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("vm fork: tempfile: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if _, err := os.Stat(tmpName); err == nil {
			_ = os.Remove(tmpName)
		}
	}()

	for i, pg := range pages {
		// M0146-0063: redo reads these pages back through smgr, which
		// verifies the data-page checksum when the cluster has them. A
		// cluster without checksums ignores pd_checksum, so the pages are
		// stamped either way, as smgr's own writes are when they are on.
		pg = PageSetChecksumCopy(pg, BlockNumber(i))
		if _, err := tmp.Write(pg); err != nil {
			return fmt.Errorf("vm fork: write page: %w", err)
		}
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("vm fork: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("vm fork: close: %w", err)
	}
	closed = true
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("vm fork: rename: %w", err)
	}
	return nil
}

// ReadVMFork reads a PG-compatible VM fork file and returns per-block bit
// masks indexed by heap block number. Returns nil if the file does not exist.
func ReadVMFork(path string) ([]uint8, error) { return readVMFork(path, false) }

// readVMFork is ReadVMFork; with verify a page that fails its checksum counts
// as all clear (vm_readbuf reads with RBM_ZERO_ON_ERROR). Such a page is one
// PostgreSQL's recovery found torn: it zeroes the buffer, and leaves the file
// alone, with bits that the recovery cleared. A page without a checksum was
// written by an older goopg and is taken as it is.
func readVMFork(path string, verify bool) ([]uint8, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("vm fork: read %q: %w", path, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if len(data)%BlockSize != 0 {
		return nil, fmt.Errorf("vm fork: %q: size %d not a multiple of page size %d", path, len(data), BlockSize)
	}

	numPages := len(data) / BlockSize
	masks := make([]uint8, 0, numPages*vmMaxHeapPagesPerPage)
	for i := 0; i < numPages; i++ {
		pageOff := i * BlockSize
		page := data[pageOff : pageOff+BlockSize]
		if sum := MustHeader(page).Checksum(); verify && sum != 0 && sum != PageChecksum(page, BlockNumber(i)) {
			clear(page)
		}
		masks = appendVMPage(masks, page)
	}
	return masks, nil
}

// DeleteVMFork removes the _vm fork file for a relation.
func DeleteVMFork(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("vm fork: remove %q: %w", path, err)
	}
	return nil
}

// VMSaveForks writes per-relation VM fork files for all tracked relations
// under dataDir. Also removes stale fork files for relations no longer tracked.
//
// M0146-0063: it runs at every checkpoint, not only at shutdown, so the map is
// snapshotted under the lock and written outside it: an insert's ClearBlock
// must not wait for the forks' fsyncs. The snapshot is a state at or after the
// checkpoint's redo pointer; every later change is in the WAL replay applies
// to the files.
func (v *VisibilityMap) VMSaveForks(dataDir string, prevKeys map[vmKey]bool) error {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	snap := make(map[vmKey][]uint8, len(v.pages))
	for key, pages := range v.pages {
		snap[key] = append([]uint8(nil), pages...)
	}
	dropped := v.dropped
	v.dropped = nil
	v.mu.Unlock()

	// A relation DropRelation forgot loses its fork file. A TRUNCATE keeps
	// the relfilenode, and a fork left behind would hand the relation's new
	// rows the old bits at the next load. A relation tracked again since
	// (VACUUM set new bits) is rewritten below instead.
	for key := range dropped {
		if _, ok := snap[key]; ok {
			continue
		}
		rfn := RelFileNode{DBOid: key.DBOid, RelOid: key.RelOid, Fork: VisibilityMapFork}
		if err := DeleteVMFork(RelForkPath(dataDir, rfn)); err != nil {
			v.redrop(dropped)
			return fmt.Errorf("vm: delete dropped fork for %d/%d: %w", key.DBOid, key.RelOid, err)
		}
	}

	for key, pages := range snap {
		rfn := RelFileNode{DBOid: key.DBOid, RelOid: key.RelOid, Fork: VisibilityMapFork}
		path := RelForkPath(dataDir, rfn)
		if err := WriteVMFork(path, pages); err != nil {
			return fmt.Errorf("vm: save fork for %d/%d: %w", key.DBOid, key.RelOid, err)
		}
	}

	// Remove stale fork files for relations no longer tracked.
	if prevKeys != nil {
		for key := range prevKeys {
			if _, ok := snap[key]; ok {
				continue
			}
			rfn := RelFileNode{DBOid: key.DBOid, RelOid: key.RelOid, Fork: VisibilityMapFork}
			path := RelForkPath(dataDir, rfn)
			if err := DeleteVMFork(path); err != nil {
				return fmt.Errorf("vm: delete stale fork for %d/%d: %w", key.DBOid, key.RelOid, err)
			}
		}
	}

	return nil
}

// redrop puts back dropped-relation keys a failed save did not get to remove.
func (v *VisibilityMap) redrop(keys map[vmKey]bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.dropped == nil {
		v.dropped = make(map[vmKey]bool, len(keys))
	}
	for k := range keys {
		v.dropped[k] = true
	}
}

// VMRelations returns the set of relation keys currently tracked by the VM.
func (v *VisibilityMap) VMRelations() map[vmKey]bool {
	if v == nil {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	keys := make(map[vmKey]bool, len(v.pages))
	for k := range v.pages {
		keys[k] = true
	}
	return keys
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

	loaded := make(map[vmKey][]uint8)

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
			masks, err := readVMFork(path, verify)
			if err != nil {
				return fmt.Errorf("vm: load %q: %w", path, err)
			}
			if masks != nil {
				key := vmKey{DBOid: dbOid, RelOid: relOid}
				loaded[key] = masks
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
	v.pages = loaded
	v.mu.Unlock()
	return nil
}
