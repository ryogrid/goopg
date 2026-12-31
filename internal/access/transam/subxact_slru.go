package transam

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/file"
)

// pg_subtrans SLRU layout constants. Unlike CLOG (2 bits per XID), pg_subtrans
// stores a full 4-byte parent TransactionId per XID, so the packing is far
// looser: 8192/4 = 2048 XIDs per page, 32 pages per segment file (named %04X of
// segno). See postgres/src/backend/access/transam/subtrans.c:
//
//	#define SUBTRANS_XACTS_PER_PAGE (BLCKSZ / sizeof(TransactionId))  // = 2048
//	SLRU_PAGES_PER_SEGMENT = 32 (postgres/src/include/access/slru.h)
//
// and the page/segment math in SubTransSetParent / SubTransGetParent.
const (
	subtransBytesPerXact    = 4                                              // sizeof(TransactionId)
	subtransXactsPerPage    = storage.BlockSize / subtransBytesPerXact       // 2048 with BLCKSZ=8192
	subtransPagesPerSegment = 32                                             // SLRU_PAGES_PER_SEGMENT
	subtransXactsPerSegment = subtransXactsPerPage * subtransPagesPerSegment // 65536
)

// SubtransSLRU is a PG-byte-compatible mirror of pg_subtrans: a flat SLRU that
// maps every subtransaction XID to its immediate parent TransactionId, stored
// as a little-endian uint32 at the XID's 4-byte slot. Segment files are named
// like CLOG segments (%04X of segno) and live under dir.
//
// This implements gap G5 (persistent pg_subtrans): the parent links survive a
// restart, mirroring upstream subtrans.c. Only parent links are stored here —
// abort status stays in CLOG / in-memory (PG's pg_subtrans likewise only holds
// parent TransactionIds, never abort flags).
//
// Thread-safe: a single mutex guards the on-disk writes, consistent with the
// locking discipline in clog.go.
type SubtransSLRU struct {
	mu  sync.Mutex
	dir string
}

// OpenSubtransSLRU opens (or creates) the pg_subtrans SLRU mirror under dir.
// The directory is created if missing. Segment files are created lazily on the
// first SetParent call, mirroring clog.go's lazy segment creation.
func OpenSubtransSLRU(dir string) (*SubtransSLRU, error) {
	if err := os.MkdirAll(dir, fileperm.Dir()); err != nil {
		return nil, fmt.Errorf("subtrans slru: mkdir %q: %w", dir, err)
	}
	return &SubtransSLRU{dir: dir}, nil
}

// Dir returns the pg_subtrans directory this mirror writes to. Intended for
// tests / introspection.
func (s *SubtransSLRU) Dir() string {
	return s.dir
}

// segmentByteOffset returns the segment number and the byte offset within that
// segment file at which xid's 4-byte parent slot lives. Mirrors subtrans.c's
// TransactionIdToPage / TransactionIdToEntry arithmetic, scaled to 4-byte
// entries and BLCKSZ pages.
func subtransLocate(xid storage.TransactionID) (segNo uint64, byteOffset int64) {
	segNo = uint64(xid) / subtransXactsPerSegment
	xidInSeg := uint64(xid) % subtransXactsPerSegment
	pageInSeg := xidInSeg / subtransXactsPerPage
	xidInPage := xidInSeg % subtransXactsPerPage
	byteOffset = int64(pageInSeg)*int64(storage.BlockSize) + int64(xidInPage)*int64(subtransBytesPerXact)
	return segNo, byteOffset
}

// SetParent records that xid's parent (immediate enclosing transaction) is
// parent, writing the 4-byte little-endian parent TransactionId into the
// matching pg_subtrans segment file. The segment file is extended in BLCKSZ
// page units (so SimpleLruReadPage_ReadOnly always sees a complete page).
// Mirrors subtrans.c:SubTransSetParent and the segment/extend structure of
// clog.go's mirrorToSLRUUnlocked. As in PostgreSQL (SYNC_HANDLER_NONE) nothing
// here is fsynced: after an operating system crash WAL replay gives each
// subtransaction its status in clog, and its parent does not matter any more.
//
// XIDs below FirstNormalTransactionID are skipped: PG never records a parent
// for the bootstrap/frozen/invalid XIDs (see subtrans.c, which is only ever
// called for real subtransaction XIDs), and leaving those slots zero keeps
// basebackup byte-equality with PG's own pg_subtrans.
func (s *SubtransSLRU) SetParent(xid, parent storage.TransactionID) error {
	if xid < FirstNormalTransactionID {
		return nil
	}
	segNo, byteOffset := subtransLocate(xid)
	// The page index within the segment that must exist to hold xid's slot.
	xidInSeg := uint64(xid) % subtransXactsPerSegment
	pageInSeg := xidInSeg / subtransXactsPerPage
	minSize := (int64(pageInSeg) + 1) * int64(storage.BlockSize)

	var le [subtransBytesPerXact]byte
	le[0] = byte(parent)
	le[1] = byte(parent >> 8)
	le[2] = byte(parent >> 16)
	le[3] = byte(parent >> 24)

	s.mu.Lock()
	defer s.mu.Unlock()

	segPath := filepath.Join(s.dir, fmt.Sprintf("%04X", segNo))
	f, err := os.OpenFile(segPath, os.O_RDWR|os.O_CREATE, fileperm.File())
	if err != nil {
		return fmt.Errorf("subtrans slru: open %q: %w", segPath, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("subtrans slru: stat %q: %w", segPath, err)
	}
	if fi.Size() < minSize {
		if err := f.Truncate(minSize); err != nil {
			return fmt.Errorf("subtrans slru: extend %q: %w", segPath, err)
		}
	}
	if _, err := f.WriteAt(le[:], byteOffset); err != nil {
		return fmt.Errorf("subtrans slru: write %q@%d: %w", segPath, byteOffset, err)
	}
	return nil
}

// ExtendForXID is subtrans.c ExtendSUBTRANS: when newestXact is the first
// XID of a pg_subtrans page (or FirstNormalTransactionId), the page is
// zeroed (ZeroSUBTRANSPage), extending the segment file to cover it.
// GetNewTransactionId calls it for every XID it hands out, top-level or
// subtransaction, so the SLRU always holds a page for every assigned XID
// even when no subtransaction ever writes there. PG zeroes the page in a
// shared buffer and writes it at the next checkpoint; goopg's SLRU is
// write-through, so the page reaches the file at once. M0149-0016c.
func (s *SubtransSLRU) ExtendForXID(newestXact storage.TransactionID) error {
	if uint64(newestXact)%subtransXactsPerPage != 0 && newestXact != FirstNormalTransactionID {
		return nil
	}
	segNo, _ := subtransLocate(newestXact)
	pageInSeg := (uint64(newestXact) % subtransXactsPerSegment) / subtransXactsPerPage
	pageOff := int64(pageInSeg) * int64(storage.BlockSize)

	s.mu.Lock()
	defer s.mu.Unlock()
	segPath := filepath.Join(s.dir, fmt.Sprintf("%04X", segNo))
	f, err := os.OpenFile(segPath, os.O_RDWR|os.O_CREATE, fileperm.File())
	if err != nil {
		return fmt.Errorf("subtrans slru: open %q: %w", segPath, err)
	}
	defer f.Close()
	if _, err := f.WriteAt(make([]byte, storage.BlockSize), pageOff); err != nil {
		return fmt.Errorf("subtrans slru: zero page %d of %q: %w", pageInSeg, segPath, err)
	}
	return nil
}

// GetParent returns the recorded parent TransactionId for xid, or
// storage.InvalidTransactionID (0) when xid has no entry (never registered,
// out of range, or below FirstNormalTransactionID). Reads the 4-byte
// little-endian slot from the matching segment file. Mirrors
// subtrans.c:SubTransGetParent.
func (s *SubtransSLRU) GetParent(xid storage.TransactionID) (storage.TransactionID, error) {
	if xid < FirstNormalTransactionID {
		return storage.InvalidTransactionID, nil
	}
	segNo, byteOffset := subtransLocate(xid)

	s.mu.Lock()
	defer s.mu.Unlock()

	segPath := filepath.Join(s.dir, fmt.Sprintf("%04X", segNo))
	f, err := os.Open(segPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return storage.InvalidTransactionID, nil
		}
		return storage.InvalidTransactionID, fmt.Errorf("subtrans slru: open %q: %w", segPath, err)
	}
	defer f.Close()

	var le [subtransBytesPerXact]byte
	if _, err := f.ReadAt(le[:], byteOffset); err != nil {
		if errors.Is(err, io.EOF) {
			// Slot not yet written — treated as unset.
			return storage.InvalidTransactionID, nil
		}
		return storage.InvalidTransactionID, fmt.Errorf("subtrans slru: read %q@%d: %w", segPath, byteOffset, err)
	}
	parent := storage.TransactionID(le[0]) |
		storage.TransactionID(le[1])<<8 |
		storage.TransactionID(le[2])<<16 |
		storage.TransactionID(le[3])<<24
	return parent, nil
}

// ScanParents reads every segment file under the SLRU directory and returns the
// recorded subxid → parent links (gap G5 read path / restore-on-restart). It is
// the inverse of the page/segment arithmetic in subtransLocate + SetParent:
//
//	xid = segNo*subtransXactsPerSegment
//	    + pageInSeg*subtransXactsPerPage
//	    + xidInPage
//
// Only slots whose parent is a normal XID (>= FirstNormalTransactionID) are
// returned; zero slots — never-written entries, and the bootstrap-zeroed 0000
// segment created by initdb — are skipped, so a freshly-initialised cluster
// scans to an empty map. A segment that was extended only far enough to hold its
// highest written slot yields a short final page; whatever bytes exist are
// decoded and any trailing partial slot is ignored. Mirrors the structure of
// clog.go's SLRU backfill on the recovery path.
func (s *SubtransSLRU) ScanParents() (map[storage.TransactionID]storage.TransactionID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[storage.TransactionID]storage.TransactionID)
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("subtrans slru: readdir %q: %w", s.dir, err)
	}

	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		// Segment files are named exactly "%04X" (4 uppercase hex digits).
		var segNo uint64
		if n, perr := fmt.Sscanf(name, "%04X", &segNo); perr != nil || n != 1 || len(name) != 4 {
			continue
		}
		segPath := filepath.Join(s.dir, name)
		data, rerr := os.ReadFile(segPath)
		if rerr != nil {
			return nil, fmt.Errorf("subtrans slru: read %q: %w", segPath, rerr)
		}
		segBase := segNo * subtransXactsPerSegment
		// Walk every complete 4-byte slot; a slot maps to its XID via the page
		// layout (subtransPagesPerSegment pages of subtransXactsPerPage slots).
		nSlots := len(data) / subtransBytesPerXact
		for slot := 0; slot < nSlots; slot++ {
			off := slot * subtransBytesPerXact
			parent := storage.TransactionID(data[off]) |
				storage.TransactionID(data[off+1])<<8 |
				storage.TransactionID(data[off+2])<<16 |
				storage.TransactionID(data[off+3])<<24
			if parent < FirstNormalTransactionID {
				continue // zero/unset slot, or a non-normal parent we never write
			}
			pageInSeg := uint64(off) / uint64(storage.BlockSize)
			xidInPage := (uint64(off) % uint64(storage.BlockSize)) / subtransBytesPerXact
			xid := storage.TransactionID(segBase + pageInSeg*subtransXactsPerPage + xidInPage)
			if xid < FirstNormalTransactionID {
				continue
			}
			out[xid] = parent
		}
	}
	return out, nil
}

// ClearFrom removes the links of nextXid and all later xids, none of which is
// assigned yet. The links are written at once but the WAL of their transactions
// is not, so a crash can take back xids that still have a link here. The xids
// are then given to other transactions, for which the links are wrong.
// PostgreSQL zeroes the active pages for that (StartupSUBTRANS).
func (s *SubtransSLRU) ClearFrom(nextXid storage.TransactionID) error {
	nextXid = max(nextXid, FirstNormalTransactionID)
	segNo, byteOffset := subtransLocate(nextXid)
	page := int64(uint64(nextXid) / subtransXactsPerPage)
	pageEnd := (byteOffset/storage.BlockSize + 1) * storage.BlockSize

	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("subtrans slru: readdir %q: %w", s.dir, err)
	}
	for _, entry := range entries {
		seg, ok := parseSLRUSegName(entry.Name())
		if !ok || entry.IsDir() || len(entry.Name()) != 4 {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		if seg != int64(segNo) {
			if SubtransPagePrecedes(page, seg*subtransPagesPerSegment) {
				if err := os.Remove(path); err != nil {
					return fmt.Errorf("subtrans slru: remove %q: %w", path, err)
				}
			}
			continue
		}
		if err := clearSubtransSegment(path, byteOffset, pageEnd); err != nil {
			return fmt.Errorf("subtrans slru: clear %q from %d: %w", path, byteOffset, err)
		}
	}
	return nil
}

// clearSubtransSegment zeroes a segment file from off to pageEnd and cuts it
// there. It is synced if a link was there: if an operating system crash brought
// the link back, the xid could be in use by then.
func clearSubtransSegment(path string, off, pageEnd int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	tail, err := io.ReadAll(io.NewSectionReader(f, off, 1<<62-off))
	if err != nil {
		return err
	}
	if len(bytes.Trim(tail, "\x00")) == 0 {
		return nil
	}
	if off+int64(len(tail)) > pageEnd {
		if err := f.Truncate(pageEnd); err != nil {
			return err
		}
		tail = tail[:pageEnd-off]
	}
	if _, err := f.WriteAt(make([]byte, len(tail)), off); err != nil {
		return err
	}
	return file.Sync(f)
}

// SubtransPagePrecedes reports whether SLRU page1 logically precedes page2 in
// the wraparound-aware XID page space, analogous to CLOGPagePrecedes but
// scaled to pg_subtrans's XIDs-per-page (subtransXactsPerPage instead of
// clogXactsPerPage). Mirrors the page-comparison semantics SimpleLruTruncate
// relies on (postgres/src/backend/access/transam/subtrans.c /
// SlruPagePrecedesUnitTests) — see CLOGPagePrecedes for the shared reasoning.
func SubtransPagePrecedes(page1, page2 int64) bool {
	xid1 := storage.TransactionID(uint64(page1)*uint64(subtransXactsPerPage)) + FirstNormalTransactionID + 1
	xid2 := storage.TransactionID(uint64(page2)*uint64(subtransXactsPerPage)) + FirstNormalTransactionID + 1
	return txnPrecedes(xid1, xid2) &&
		txnPrecedes(xid1, xid2+subtransXactsPerPage-1)
}

// TruncateBefore unlinks pg_subtrans/ segment files whose highest page
// strictly precedes the SLRU page containing oldestXact (wraparound-aware via
// SubtransPagePrecedes). The segment straddling oldestXact's page (and all
// newer segments) is kept. Idempotent and safe to call repeatedly with the
// same or an older XID.
//
// Mirrors PG subtrans.c:TruncateSUBTRANS(oldestXact), with one deliberate
// difference: upstream never WAL-logs this truncation because pg_subtrans is
// disposable across a crash (StartupSUBTRANS just zeroes the active page on
// restart). goopg persists pg_subtrans across a restart (gap G5, see
// SubxactMap's doc comment) by design, but the truncation itself still needs
// no WAL record: a crash between removing segments here simply leaves a few
// extra, already-truncatable segment files on disk, retried at the next
// checkpoint — never a correctness hazard, since a caller must never consult
// a parent link for an XID below the horizon its own snapshot logic already
// treats as long-since resolved (see SubxactMap.Truncate's doc comment).
func (s *SubtransSLRU) TruncateBefore(oldestXact storage.TransactionID) error {
	if oldestXact < FirstNormalTransactionID {
		return nil // never truncate the bootstrap/frozen range
	}
	cutoffPage := int64(uint64(oldestXact) / uint64(subtransXactsPerPage))

	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("subtrans slru: readdir %q: %w", s.dir, err)
	}
	const pagesPerSeg = int64(subtransPagesPerSegment)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || len(name) != 4 {
			continue
		}
		segNo, ok := parseSLRUSegName(name)
		if !ok {
			continue
		}
		// The highest page held by this segment.
		lastPageOfSeg := segNo*pagesPerSeg + (pagesPerSeg - 1)
		// Removable iff the segment's last page strictly precedes the cutoff
		// page — i.e. the entire segment is older than oldestXact's page.
		if SubtransPagePrecedes(lastPageOfSeg, cutoffPage) {
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("subtrans slru: remove %q: %w", name, err)
			}
		}
	}
	return nil
}
