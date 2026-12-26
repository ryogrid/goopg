package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// FSM fork page layout (mirrors PG fsm_internals.h / fsmpage.c).
//
// Each FSM page is BlockSize bytes with a standard PageHeaderData followed by
// FSMPageData (fp_next_slot + fp_nodes binary tree).
//
//	const (
//		fsmPageHeaderSize  = SizeOfPageHeaderData // 24
//		fsmNextSlotSize    = 4                    // int32
//		fsmNodesPerPage    = BlockSize - fsmPageHeaderSize - fsmNextSlotSize
//		fsmNonLeafNodes    = BlockSize/2 - 1
//		fsmLeafNodes       = fsmNodesPerPage - fsmNonLeafNodes
//		fsmSlotsPerPage    = fsmLeafNodes
//	)
//
// The fp_nodes array is a binary tree stored in heap order:
//   - Internal nodes at indices 0..fsmNonLeafNodes-1 (each = max of children)
//   - Leaf nodes at indices fsmNonLeafNodes..fsmNodesPerPage-1 (category per slot)
//   - left_child(n) = 2*n+1, right_child(n) = 2*n+2
//
// Multi-level structure:
//   - Level 0: leaf pages, each covering up to fsmSlotsPerPage heap pages
//   - Level 1+: each page summarizes fsmSlotsPerPage pages from the level below
//   - Physical order: level 0 first, then level 1, ..., root last

const (
	// FSM_CATEGORIES is the number of free-space categories.
	FSM_CATEGORIES = 256
	// FSM_CAT_STEP is the byte range each category covers.
	FSM_CAT_STEP = BlockSize / FSM_CATEGORIES // 32 for 8k pages

	fsmPageHeaderSize = SizeOfPageHeaderData // 24
	fsmNextSlotSize   = 4                    // int32 fp_next_slot
	fsmNodesPerPage   = BlockSize - fsmPageHeaderSize - fsmNextSlotSize
	fsmNonLeafNodes   = BlockSize/2 - 1
	fsmLeafNodes      = fsmNodesPerPage - fsmNonLeafNodes
	fsmSlotsPerPage   = fsmLeafNodes

	// MaxFSMRequestSize is the maximum heap tuple size — the largest free-space
	// request the FSM can satisfy. Category 255 represents >= this value.
	// PG: MaxHeapTupleSize = BLCKSZ - MAXALIGN(SizeOfPageHeaderData +
	// sizeof(ItemIdData)) (htup_details.h) — 8160, not 8164: the header and
	// line pointer are MAXALIGNed together (M0146-0216).
	MaxFSMRequestSize = pgMaxFSMRequestSize
)

// fsmSpaceAvailToCat converts available free bytes to an FSM category (0–255).
// Mirrors PG's fsm_space_avail_to_cat.
func fsmSpaceAvailToCat(avail uint16) uint8 {
	if avail >= MaxFSMRequestSize {
		return 255
	}
	cat := avail / FSM_CAT_STEP
	if cat > 254 {
		cat = 254
	}
	return uint8(cat)
}

// fsmSpaceCatToAvail returns the lower bound of free space for a category.
// Mirrors PG's fsm_space_cat_to_avail.
func fsmSpaceCatToAvail(cat uint8) uint16 {
	if cat == 255 {
		return MaxFSMRequestSize
	}
	return uint16(cat) * FSM_CAT_STEP
}

// buildFSMPage builds a single FSM page from leaf categories. Returns a
// BlockSize-byte slice with a valid page header and FSM tree. numSlots
// specifies how many leaf slots to populate (≤ fsmSlotsPerPage); remaining
// slots stay zero.
func buildFSMPage(categories []uint8, numSlots int) []byte {
	p := make([]byte, BlockSize)

	// Init page header (zeros page, sets lower/upper/special/pagesize).
	_ = InitPage(p) // error only when len(p) != BlockSize — we just allocated it

	// fp_next_slot at offset SizeOfPageHeaderData (24), 4 bytes, LE.
	fpNextSlot := uint32(0) // round-robin starts at 0
	binary.LittleEndian.PutUint32(p[fsmPageHeaderSize:fsmPageHeaderSize+fsmNextSlotSize], fpNextSlot)

	// fp_nodes starts at offset 28.
	nodesStart := fsmPageHeaderSize + fsmNextSlotSize

	// Write leaf values into the leaf portion of the nodes array.
	leafStart := fsmNonLeafNodes
	for i := 0; i < numSlots && i < fsmSlotsPerPage; i++ {
		p[nodesStart+leafStart+i] = categories[i]
	}

	// Compute internal nodes bottom-up: max of children.
	// Some internal-node children fall beyond the end of fp_nodes
	// (the tree is larger than the data it holds); treat those as 0.
	for i := fsmNonLeafNodes - 1; i >= 0; i-- {
		leftIdx := 2*i + 1
		rightIdx := 2*i + 2
		var left, right uint8
		if leftIdx < fsmNodesPerPage {
			left = p[nodesStart+leftIdx]
		}
		if rightIdx < fsmNodesPerPage {
			right = p[nodesStart+rightIdx]
		}
		if left > right {
			p[nodesStart+i] = left
		} else {
			p[nodesStart+i] = right
		}
	}

	return p
}

// fsmPageMaxCat is the maximum category an FSM page holds. fp_nodes[0] is the
// root of the max-tree buildFSMPage computes bottom-up, so it IS that maximum
// and no scan is needed.
//
// review/260831 ST-7: buildFSMTree used to call parseFSMPage on every page it
// had just built, purely to learn this one byte — and parseFSMPage allocates a
// full fsmSlotsPerPage slice and walks the whole node array to produce it.
func fsmPageMaxCat(p []byte) uint8 {
	if len(p) != BlockSize {
		return 0
	}
	return p[fsmPageHeaderSize+fsmNextSlotSize]
}

// parseFSMPage reads leaf categories from an FSM page. Returns the slice of
// leaf-node category values (up to fsmSlotsPerPage entries). Also returns the
// maximum category stored anywhere in the page (internal or leaf nodes).
func parseFSMPage(p []byte) (cats []uint8, maxCat uint8) {
	if len(p) != BlockSize {
		return nil, 0
	}
	nodesStart := fsmPageHeaderSize + fsmNextSlotSize
	leafStart := fsmNonLeafNodes
	cats = make([]uint8, fsmSlotsPerPage)
	maxCat = uint8(0)
	for i := 0; i < fsmSlotsPerPage; i++ {
		c := p[nodesStart+leafStart+i]
		cats[i] = c
		if c > maxCat {
			maxCat = c
		}
	}
	// Also check internal nodes for max (belt-and-suspenders).
	for i := 0; i < fsmNonLeafNodes; i++ {
		if c := p[nodesStart+i]; c > maxCat {
			maxCat = c
		}
	}
	return cats, maxCat
}

// RelForkPath returns the absolute filesystem path for a relation fork file.
// Mirrors Manager.relPath but is a free function usable without a Manager
// instance (e.g. during checkpoint save).
func RelForkPath(dataDir string, rfn RelFileNode) string {
	base := filepath.Join(dataDir, relDir(rfn))
	switch rfn.Fork {
	case MainFork:
		return filepath.Join(base, fmt.Sprint(rfn.RelOid))
	case FSMFork:
		return filepath.Join(base, fmt.Sprintf("%d_fsm", rfn.RelOid))
	case VisibilityMapFork:
		return filepath.Join(base, fmt.Sprintf("%d_vm", rfn.RelOid))
	case InitFork:
		return filepath.Join(base, fmt.Sprintf("%d_init", rfn.RelOid))
	}
	return filepath.Join(base, fmt.Sprintf("%d_fork%d", rfn.RelOid, rfn.Fork))
}

// WriteFSMFork writes a PG-compatible FSM fork file for one relation.
// freeSpace is a slice indexed by heap block number; each entry is the
// approximate free bytes available on that page.
func WriteFSMFork(path string, freeSpace []uint16) error {
	return writeForkFile(path, fsmForkPages(freeSpace), false, true)
}

func fsmForkPages(freeSpace []uint16) [][]byte {
	cats := make([]uint8, len(freeSpace))
	for i, free := range freeSpace {
		cats[i] = fsmSpaceAvailToCat(free)
	}
	// PG's physical layout (fsm_logical_to_physical). M0149-0016h.
	return buildFSMTree(cats)
}

// writeForkFile replaces the fork file at path (temp + rename), or removes it if
// there are no pages. With checksums every page carries pd_checksum for its block
// number, as PG's buffer manager writes it (PageSetChecksumInplace). sync is
// pg_fsync's enableFsync.
func writeForkFile(path string, pages [][]byte, checksums, sync bool) error {
	w := forkWriter{checksums: checksums, sync: sync}
	if err := w.write(path, pages); err != nil {
		return err
	}
	return w.flush()
}

// forkWriter replaces many fork files. Files are synced in groups after they
// are written: an fsync commits the file system's journal, and a write between
// two of them would make the next one commit again.
type forkWriter struct {
	checksums, sync bool
	pending         []pendingFork
}

type pendingFork struct {
	tmp  *os.File
	path string
}

const forkWriterGroup = 256 // files that are open at a time

func (w *forkWriter) write(path string, pages [][]byte) error {
	if len(pages) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("fork %q: %w", path, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), fileperm.Dir()); err != nil {
		return fmt.Errorf("fork %q: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("fork %q: %w", path, err)
	}
	err = tmp.Chmod(fileperm.File()) // CreateTemp makes the file 0600
	for i, pg := range pages {
		if err != nil {
			break
		}
		if w.checksums {
			pg = PageSetChecksumCopy(pg, BlockNumber(i))
		}
		_, err = tmp.Write(pg)
	}
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("fork %q: %w", path, err)
	}
	w.pending = append(w.pending, pendingFork{tmp, path})
	if len(w.pending) >= forkWriterGroup {
		return w.flush()
	}
	return nil
}

// flush makes the written files durable and puts them in their places. The
// caller calls it at the end, also after a failed write.
func (w *forkWriter) flush() error {
	pending := w.pending
	w.pending = nil
	if w.sync {
		for _, p := range pending {
			_ = syncFileRangeHint(p.tmp, 0, 0) // only starts the writes early
		}
	}
	var failed error
	for _, p := range pending {
		var err error
		if w.sync && failed == nil {
			err = file.Sync(p.tmp)
		}
		if cerr := p.tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil && failed == nil {
			err = os.Rename(p.tmp.Name(), p.path)
		}
		if err != nil && failed == nil {
			failed = fmt.Errorf("fork %q: %w", p.path, err)
		}
		if failed != nil {
			_ = os.Remove(p.tmp.Name())
		}
	}
	return failed
}

// buildFSMTree lays the FSM fork out as PostgreSQL does (freespace.c):
// FSM_TREE_DEPTH (3) levels, addressed (level, logpageno) and stored at
// fsm_logical_to_physical's block — the root at block 0, then depth-first,
// each upper page before the pages under it. The fork ends at the last leaf
// page's block, as fsm_extend leaves it. goopg used to write its own
// leaves-first layout, which a PG node misreads and which goopg could not
// read back from a PG-written fork (M0149-0016h, recovery/t/008).
func buildFSMTree(cats []uint8) [][]byte {
	if len(cats) == 0 {
		return nil
	}
	leaves := (len(cats) + fsmSlotsPerPage - 1) / fsmSlotsPerPage
	nblocks := fsmLogicalToPhysical(fsmAddr{level: fsmBottomLevel, logpageno: uint32(leaves - 1)}) + 1
	pages := make([][]byte, nblocks)
	// Level 0: the heap blocks' categories; each upper level: the maxima of
	// the pages below it.
	levelCats := cats
	for level := fsmBottomLevel; level <= fsmRootLevel; level++ {
		var upper []uint8
		for lp := 0; lp*fsmSlotsPerPage < len(levelCats) || (lp == 0 && len(levelCats) == 0); lp++ {
			end := min((lp+1)*fsmSlotsPerPage, len(levelCats))
			pg := buildFSMPage(levelCats[lp*fsmSlotsPerPage:end], end-lp*fsmSlotsPerPage)
			pages[fsmLogicalToPhysical(fsmAddr{level: level, logpageno: uint32(lp)})] = pg
			upper = append(upper, fsmPageMaxCat(pg))
		}
		levelCats = upper
	}
	for i := range pages {
		if pages[i] == nil {
			pages[i] = buildFSMPage(nil, 0)
		}
	}
	return pages
}

// ReadFSMFork reads an FSM fork in PG's layout and returns the free-space
// estimates indexed by heap block number. Returns nil if the file does not
// exist or holds no leaf page (fresh cluster / no FSM data yet, or a fork
// truncated to its upper pages).
func ReadFSMFork(path string) ([]uint16, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("fsm fork: read %q: %w", path, err)
	}
	if len(data) == 0 {
		return nil, nil
	}
	if len(data)%BlockSize != 0 {
		return nil, fmt.Errorf("fsm fork: %q: size %d not a multiple of page size %d", path, len(data), BlockSize)
	}

	numPages := len(data) / BlockSize
	if numPages == 0 {
		return nil, nil
	}

	// PG's layout (freespace.c): leaf page logpageno at
	// fsm_logical_to_physical(0, logpageno). A fork may end anywhere — PG
	// reads a page past the end as empty (fsm_readbuf without extend), and a
	// truncation (FreeSpaceMapPrepareTruncateRel) or a fork rebuilt from
	// replayed hint FPIs can leave fewer pages than a full tree — so every
	// leaf page that exists is read and the rest are empty. M0149-0016h.
	var freeSpace []uint16
	for lp := uint32(0); ; lp++ {
		blk := fsmLogicalToPhysical(fsmAddr{level: fsmBottomLevel, logpageno: lp})
		if int(blk) >= numPages {
			break
		}
		cats, _ := parseFSMPage(data[int(blk)*BlockSize : int(blk+1)*BlockSize])
		for _, c := range cats {
			freeSpace = append(freeSpace, fsmSpaceCatToAvail(c))
		}
	}
	return freeSpace, nil
}

// FSMSaveForks writes the FSM forks that changed since the last save, and removes
// those of relations that DropRelation forgot. The checkpointer calls it, as PG's
// checkpoint writes the dirty buffers of the fork. The files are written outside
// the lock.
func (f *FSM) FSMSaveForks(dataDir string) error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	snap := make(map[fsmKey][]uint16, len(f.dirty))
	for key := range f.dirty {
		snap[key] = append([]uint16(nil), f.pages[key]...)
	}
	f.dirty = nil
	f.mu.Unlock()

	w := forkWriter{checksums: f.checksums.Load(), sync: !f.noSync.Load()}
	var err error
	for key, pages := range snap {
		path := RelForkPath(dataDir, RelFileNode{DBOid: key.DBOid, RelOid: key.RelOid, Fork: FSMFork})
		if err = w.write(path, fsmForkPages(pages)); err != nil {
			break
		}
	}
	if err = errors.Join(err, w.flush()); err != nil {
		f.mu.Lock()
		for key := range snap {
			f.touchLocked(key)
		}
		f.mu.Unlock()
		return fmt.Errorf("fsm: %w", err)
	}
	return nil
}

// FSMLoadForks scans dataDir for _fsm fork files and loads them into the FSM.
func (f *FSM) FSMLoadForks(dataDir string) error {
	if f == nil {
		return nil
	}

	loaded := make(map[fsmKey][]uint16)

	// Scan base/ directories for _fsm files.
	baseDir := filepath.Join(dataDir, "base")
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // fresh cluster
		}
		return fmt.Errorf("fsm: read base dir: %w", err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dbOid, err := parseUint32(entry.Name())
		if err != nil {
			continue
		}

		dbDir := filepath.Join(baseDir, entry.Name())
		files, err := os.ReadDir(dbDir)
		if err != nil {
			continue
		}

		for _, file := range files {
			if !strings.HasSuffix(file.Name(), "_fsm") {
				continue
			}
			relOidStr := file.Name()[:len(file.Name())-4] // strip "_fsm"
			relOid, err := parseUint32(relOidStr)
			if err != nil {
				continue
			}

			path := filepath.Join(dbDir, file.Name())
			freeSpace, err := ReadFSMFork(path)
			if err != nil {
				return fmt.Errorf("fsm: load %q: %w", path, err)
			}
			if freeSpace != nil {
				key := fsmKey{DBOid: dbOid, RelOid: relOid}
				loaded[key] = freeSpace
			}
		}
	}

	// Also scan global/ for shared relations.
	globalDir := filepath.Join(dataDir, "global")
	if globalFiles, err := os.ReadDir(globalDir); err == nil {
		for _, file := range globalFiles {
			if !strings.HasSuffix(file.Name(), "_fsm") {
				continue
			}
			relOidStr := file.Name()[:len(file.Name())-4]
			relOid, err := parseUint32(relOidStr)
			if err != nil {
				continue
			}
			path := filepath.Join(globalDir, file.Name())
			freeSpace, err := ReadFSMFork(path)
			if err != nil {
				return fmt.Errorf("fsm: load %q: %w", path, err)
			}
			if freeSpace != nil {
				key := fsmKey{DBOid: 0, RelOid: relOid}
				loaded[key] = freeSpace
			}
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = make(map[fsmKey][]uint16, len(loaded))
	f.chunkMax = make(map[fsmKey][]uint16)
	f.trees = make(map[fsmKey]*fsmTree, len(loaded))
	f.dirty = nil
	f.addLocked(loaded)
	return nil
}

// parseUint32 parses a non-negative uint32 from a decimal string.
func parseUint32(s string) (uint32, error) {
	var v uint32
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 0, fmt.Errorf("not a uint32: %q", s)
		}
		v = v*10 + uint32(ch-'0')
	}
	return v, nil
}
