package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
)

// Record is one decoded WAL record from the stream.
type Record struct {
	StartLSN uint64
	EndLSN   uint64
	Payload  []byte
	XLog     *XLogDecodedRecord
	// OverwrittenRecPtr is xlogreader.c's overwrittenRecPtr: set on the
	// first record read after the reader dropped a partial record (whose
	// 0-based start this is) at an XLP_FIRST_IS_OVERWRITE_CONTRECORD page.
	// Replay of the XLOG_OVERWRITE_CONTRECORD there verifies it.
	OverwrittenRecPtr uint64
}

// ReadAll decodes every record found under walDir across ordered
// segments, into memory. Only tests use it: a start reads with walReader.
//
// Auto-detects the on-disk format via DetectWALFormat: page-emitted
// segments (WALFormatPGCompat) are walked with page-header skipping
// plus XLogRecord decode; legacy bare-record streams use the
// pre-M0014 zero-record-header EOS sentinel. The caller does not
// need to know which format is in use — the same call site handles
// both during the M0014 rollout window.
func ReadAll(walDir string, segmentSize int64) ([]Record, error) {
	first, segmentSize, err := walDirSegment(walDir, segmentSize)
	if err != nil || first < 0 {
		return nil, err
	}
	src := newWALFiles(walDir, segmentSize)
	defer src.close()
	return readRecordsOf(src, segmentSize, uint64(first)*uint64(segmentSize))
}

// readAllPageAware walks a page-emitted WAL stream (M0014-0003):
// at every page boundary skip the page header (or stop on an
// all-zero header — preallocated tail), then decode records that
// may straddle page boundaries. Record-byte LSNs include the page
// header bytes between record fragments, mirroring upstream's
// LSN-as-byte-offset semantics.
func readAllPageAware(stream []byte, segSize int64, baseOffset uint64) ([]Record, error) {
	return readRecordsOf(walMem{data: stream, base: baseOffset}, segSize, baseOffset)
}

// prevLinkError is ValidXLogRecordHeader's check of xl_prev when the previous
// record, at prev (0-based), was read. An old record of a recycled segment can
// stand exactly behind the last one and has a valid CRC.
func prevLinkError(header []byte, prev uint64) error {
	if got := binary.LittleEndian.Uint64(header[8:16]); got != prev {
		return fmt.Errorf("record with incorrect prev-link %X/%X, expected %X/%X", uint32(got>>32), uint32(got), uint32(prev>>32), uint32(prev))
	}
	return nil
}

// isXLogSwitchHeader reports whether h is an RM_XLOG_ID / XLOG_SWITCH record
// header.
func isXLogSwitchHeader(h XLogRecord) bool {
	return h.Rmid == RmgrXLog && h.Info&0xF0 == xlogXLogSwitch
}

// endOfRecord is EndRecPtr. XLogDecodeNextRecord on XLOG_SWITCH: "Pretend it
// extends to end of segment".
func endOfRecord(rec Record, segSize int64) uint64 {
	end := rec.EndLSN
	if rec.XLog != nil && isXLogSwitchHeader(rec.XLog.Header) && segSize > 0 {
		if off := end % uint64(segSize); off != 0 {
			end += uint64(segSize) - off
		}
	}
	return end
}

// (afterCorruptIsZeroTail was removed in A9 with the legacy ReadAll walk; the
// PG-frame page-aware walk uses isPreallocatedTail directly.)

// recordStartsAt reports whether stream[off:] really is the first byte of a
// record: its header decodes AND the record's own CRC checks out over the
// bytes extractRecordBytes assembles from there (page headers skipped).
//
// M0131-S30.1: used to tell a segment's unusable sub-header tail gap (stripe
// Path B's layout — bytes that belong to no record) apart from a record that
// legitimately begins there and straddles the boundary (Path A's layout). The
// CRC is the only evidence that distinguishes them, and it is the same
// evidence durableUnknownRecord uses for the neighbouring question; a false
// positive costs a 2^-32 collision on garbage, a false negative would drop a
// durable record and everything behind it.
func recordStartsAt(stream []byte, off int, pos, segSize int64) bool {
	header, _ := extractRecordBytes(stream[off:], pos, segSize, xlogRecordHeaderSize)
	if len(header) < xlogRecordHeaderSize {
		return false
	}
	if isZeroXLogRecordHeader(header) {
		return false
	}
	total := int(binary.LittleEndian.Uint32(header[0:4]))
	if total < xlogRecordHeaderSize || total > len(stream)-off {
		return false
	}
	fullBytes, _ := extractRecordBytes(stream[off:], pos, segSize, maxAlignXLog(total))
	if len(fullBytes) < total {
		return false
	}
	want := binary.LittleEndian.Uint32(header[20:24])
	return VerifyXLogRecordCRC(fullBytes[:xlogRecordHeaderSize], fullBytes[xlogRecordHeaderSize:total], want) == nil
}

// durableUnknownRecord decides whether a record whose HEADER failed validation
// is nevertheless a real, durable record — in which case it returns a non-nil
// ErrUnsupportedRecord to be surfaced to the caller, and nil when the bytes
// look like the garbage tail of a crash (the end-of-WAL case).
//
// M0131-S16.2. The two cases are distinguished exactly the way upstream's
// XLogReaderValidatePageHeader/ValidXLogRecord pair does: xl_crc is computed
// over the whole record, so a header goopg rejects (unknown rmid in
// (RM_MAX_BUILTIN_ID, 128), nonzero padding, undefined framework bits) whose
// CRC still checks out cannot be an accident — it was written by a producer
// this build does not understand. Treating that as end-of-WAL drops it and
// every record behind it, and detectWritePos then appends over the survivors,
// making the loss permanent on the first write.
//
// The residual false-positive risk is a 2^-32 CRC collision on garbage; the
// consequence of a false positive is a refused start (loud, recoverable), and
// of the false NEGATIVE this replaces, silent data loss.
func durableUnknownRecord(stream []byte, off int, pos, segSize int64, header []byte, cause error) error {
	if len(header) < xlogRecordHeaderSize {
		return nil
	}
	total := int(binary.LittleEndian.Uint32(header[0:4]))
	if total < xlogRecordHeaderSize || total > len(stream)-off {
		return nil
	}
	fullBytes, _ := extractRecordBytes(stream[off:], pos, segSize, maxAlignXLog(total))
	if len(fullBytes) < total {
		return nil
	}
	want := binary.LittleEndian.Uint32(header[20:24])
	if err := VerifyXLogRecordCRC(fullBytes[:xlogRecordHeaderSize], fullBytes[xlogRecordHeaderSize:total], want); err != nil {
		return nil
	}
	return fmt.Errorf("%w: CRC-valid record goopg cannot decode (rmid=%d xl_info=0x%02x xl_tot_len=%d): %w",
		ErrUnsupportedRecord, header[17], header[16], total, cause)
}

// endOfWAL logs where the record walk stopped and why. root-0032: reaching a
// record that fails validation ENDS recovery, it is not a fatal error — the
// same rule upstream applies in report_invalid_record/ReadRecord, which log the
// reason and finish redo at the last valid record
// (postgres/src/backend/access/transam/xlogrecovery.c). goopg used to return
// the decode error from ReadAll, which initdb.Open turned into
// "goopg: wal replay: ..." and a refused start — a permanently unstartable
// cluster.
//
// The tail past a crash is routinely unreadable: WAL bytes are written by
// concurrent appenders, so a SIGKILL can leave the first 8 bytes of a record
// header on disk at the end of one segment while the page header that would
// have flagged the continuation was never written. Reproduced exactly that way
// (segment 0x09 ending in `5a00 0800 …`, segment 0x0A's long page header
// carrying info=XLP_LONG_HEADER with xlp_rem_len=0 — no contrecord flag), which
// surfaced as "invalid record header: padding bytes nonzero"/"unknown rmid=N"
// depending on which stale bytes followed.
//
// Everything before the stop point is replayed; a record whose bytes are not
// intact was never durable, so nothing replayable is dropped.
func endOfWAL(at uint64, reason string, cause error) {
	slog.Warn("wal: end of WAL reached during replay",
		"reason", reason,
		"detail", cause,
		"lsn", at+1)
}

// isPreallocatedTail reports whether b is entirely zero — the
// preallocated zero-fill tail of a WAL segment. Scans in 64 KiB
// chunks for memory-bandwidth speed — even a 1 GiB zero tail
// completes in ~100 ms. M0088-0001.
func isPreallocatedTail(b []byte) bool {
	const chunk = 64 * 1024
	var zeros [chunk]byte
	for off := 0; off < len(b); off += chunk {
		end := off + chunk
		if end > len(b) {
			end = len(b)
		}
		seg := b[off:end]
		ref := zeros[:len(seg)]
		// bytes.Equal short-circuits on first mismatch; using []byte
		// indexed compare is just as fast and avoids an import.
		for i := range seg {
			if seg[i] != ref[i] {
				return false
			}
		}
	}
	return true
}

func readStream(walDir string, segSize int64) ([]byte, error) {
	// M0045-0001 / M0045-0003: WAL retention deletes pre-checkpoint
	// segments so segment 0 may no longer be present. Enumerate the
	// directory to find the first available segment and start from
	// there instead of always starting at 0.
	firstSegNo, err := firstAvailableSegment(walDir)
	if err != nil {
		return nil, err
	}
	if firstSegNo < 0 {
		return nil, nil // fresh cluster, no WAL
	}
	return readStreamFrom(walDir, segSize, uint64(firstSegNo))
}

// firstAvailableSegment scans walDir and returns the first segment number of
// the LIVE segment run — the longest contiguous run of segment files that ends
// at the highest-numbered one — or -1 when no WAL segments exist.
//
// root-0032: this used to return the globally smallest segment number, which
// made any hole in pg_wal fatal (readStreamFrom stops at the hole, so replay
// saw only the orphaned prefix, and detectWritePos raised "gap at segment N"
// and the server refused to start). Holes are a normal post-crash state:
// removeOldSegments walks the obsolete segments newest-first (recycling the
// newest into future slots before unlinking the rest), so a SIGKILL in the
// middle of a checkpoint's retention pass leaves the OLDEST obsolete segments
// behind with a hole above them — reproduced as {1,2} surviving while 3..0x0B
// were gone and the live stream ran 0x0C..0x30.
//
// Skipping the orphaned prefix is safe by construction: retention only ever
// removes segments below the checkpoint keep point, so the existence of a hole
// proves every segment below it was already checkpointed and is not needed for
// recovery. The leftovers are unlinked by the next checkpoint's retention pass
// (removeOldSegments re-lists the directory and removes everything < keepSeg).
// Upstream never has to make this choice because StartupXLOG begins replay at
// the checkpoint's REDO location rather than at the first retained segment
// (postgres/src/backend/access/transam/xlog.c); goopg replays the whole
// retained stream, so it has to select the run explicitly.
func firstAvailableSegment(walDir string) (int64, error) {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return -1, nil
		}
		return -1, fmt.Errorf("wal: list %s: %w", walDir, err)
	}
	segNos := make([]uint64, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		segNo, ok := parseSegmentName(e.Name())
		if !ok {
			continue
		}
		segNos = append(segNos, segNo)
	}
	if len(segNos) == 0 {
		return -1, nil
	}
	sort.Slice(segNos, func(i, j int) bool { return segNos[i] < segNos[j] })
	return int64(liveSegmentRunStart(segNos)), nil
}

// IsValidWalSegSize mirrors upstream's IsValidWalSegSize
// (postgres/src/include/access/xlog_internal.h): a power of two between
// 1 MB and 1 GB. Used to sanity-check a wal_segment_size read out of an
// on-disk long page header before trusting it.
func IsValidWalSegSize(size int64) bool {
	return size >= 1<<20 && size <= 1<<30 && size&(size-1) == 0
}

// detectSegmentSizeAt returns the cluster's wal_segment_size as recorded in
// the long page header at the head of segment segNo, or 0 when it cannot be
// determined (unreadable file, short read, non-long header, or a value that
// fails IsValidWalSegSize).
//
// Every segment file begins on a segment boundary, so buildPageHeader always
// emits the LONG form there with xlp_seg_size set to the writer's configured
// segment size — the same cross-check field upstream validates in
// XLogReaderValidatePageHeader and the same one pg_waldump's search_directory()
// uses to discover WalSegSz before it has any cluster context. Reading it back
// is therefore the authoritative answer for a caller that only has a directory
// path, and it costs one 40-byte read.
func detectSegmentSizeAt(walDir string, segNo uint64) int64 {
	f, err := openSegmentFile(walDir, segNo)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, SizeOfXLogLongPHD)
	if n, rerr := io.ReadFull(f, buf); rerr != nil || n != SizeOfXLogLongPHD {
		return 0
	}
	long, err := DecodeXLogLongPageHeader(buf)
	if err != nil {
		return 0
	}
	size := int64(long.SegSize)
	if !IsValidWalSegSize(size) {
		return 0
	}
	return size
}

// openSegmentFile opens the WAL segment for segNo on its newest timeline.
// After a promotion the segment holding the switch point exists on both
// timelines: the old copy ends at the switch point, the new one continues
// past it (XLogInitNewTimeline), so the newest is the one to read — as
// XLogFileReadAnyTLI walks the history newest timeline first. Segments
// before the switch exist only on the old timeline.
func openSegmentFile(walDir string, segNo uint64) (*os.File, error) {
	path, ok, err := newestSegmentPath(walDir, segNo, ^uint32(0))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("wal: segment %s not found in %s", FormatSegmentName(segNo), walDir)
	}
	return os.Open(path)
}

// NewestSegmentPath returns the path of segment segNo on the newest timeline
// that has a file for it in walDir (ok false when none does).
func NewestSegmentPath(walDir string, segNo uint64) (string, bool, error) {
	return newestSegmentPath(walDir, segNo, ^uint32(0))
}

// newestSegmentPath returns the path of segment segNo on the newest timeline
// at or below maxTLI that has it.
func newestSegmentPath(walDir string, segNo uint64, maxTLI uint32) (string, bool, error) {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		return "", false, fmt.Errorf("wal: readdir %s: %w", walDir, err)
	}
	best, found := uint32(0), false
	for _, e := range entries {
		tli, n, ok := ParseXLogFileName(e.Name(), 0)
		if !ok || n != segNo || tli > maxTLI || (found && tli <= best) {
			continue
		}
		best, found = tli, true
	}
	if !found {
		return "", false, nil
	}
	return filepath.Join(walDir, FormatSegmentNameTLI(segNo, best)), true, nil
}

// lastLiveSegment returns the highest segment at or after firstSegNo whose
// first page carries a valid long header FOR ITS OWN ADDRESS (magic, long
// header at the segment start, xlp_seg_size, xlp_pageaddr == segNo*segSize),
// probing only that 40-byte header per file. Segments past it are the
// preallocated (zero-filled) or recycled (stale) tail of pg_wal: upstream's
// reader treats the first such page as the end of WAL
// (XLogReaderValidatePageHeader, xlogreader.c:1250-1370), so it never reads
// them.
//
// readStreamFrom used to os.ReadFile every file until ENOENT, which on a
// cluster with max_wal_size worth of preallocated segments means 1.1 GB of
// zeros per start (TPC-DS SF1: 1 live segment, 70 preallocated) — startup
// took 5 min under disk contention (M-NIGHTLY tpcds/stage-startup-20261007).
//
// Segments up to and including the last live one are still read in full,
// invalid ones in between included, so durableWALAfter's hole detection
// sees exactly what it saw before. bounded is false — read until ENOENT, the
// old behaviour — when the probe cannot judge: segments too small to hold a
// long header (unit fixtures), or the first segment's header is itself
// invalid.
func lastLiveSegment(walDir string, segSize int64, firstSegNo uint64) (last uint64, bounded bool) {
	if segSize < SizeOfXLogLongPHD {
		return 0, false
	}
	hdr := make([]byte, SizeOfXLogLongPHD)
	live := func(segNo uint64) (exists, ok bool) {
		f, err := openSegmentFile(walDir, segNo)
		if err != nil {
			return false, false
		}
		defer f.Close()
		if n, rerr := f.ReadAt(hdr, 0); n < len(hdr) || (rerr != nil && rerr != io.EOF) {
			return true, false
		}
		v := xlogPageValidator{segSize: segSize}
		return true, v.check(hdr, segNo*uint64(segSize)) == nil
	}
	if _, ok := live(firstSegNo); !ok {
		return 0, false
	}
	last = firstSegNo
	for segNo := firstSegNo + 1; ; segNo++ {
		exists, ok := live(segNo)
		if !exists {
			break
		}
		if ok {
			last = segNo
		}
	}
	return last, true
}

// liveSegmentRunStart returns the first segment number of the longest
// contiguous run ending at the highest entry of segNos. segNos must be sorted
// ascending and non-empty. With no holes it returns segNos[0], so the common
// case is unchanged. See firstAvailableSegment for why the run — and not the
// smallest segment — defines the stream goopg replays.
func liveSegmentRunStart(segNos []uint64) uint64 {
	start := segNos[len(segNos)-1]
	for i := len(segNos) - 1; i > 0; i-- {
		if segNos[i-1]+1 != segNos[i] {
			break
		}
		start = segNos[i-1]
	}
	return start
}

// readStreamFrom concatenates all WAL segments starting at firstSegNo
// into a single byte slice. Stops on the first gap (missing segment)
// or when the last segment is shorter than segSize (lazy-grow sentinel).
// TLI-tolerant: tries TLI=1 first, then falls back to any timeline.
func readStreamFrom(walDir string, segSize int64, firstSegNo uint64) ([]byte, error) {
	// review/260831 XL-31: one segment is segSize bytes and there is usually
	// more than one, so growing from a zero-capacity slice re-copied the whole
	// stream every time it doubled. Start at one segment.
	stream := make([]byte, 0, segSize)
	lastSegNo, bounded := lastLiveSegment(walDir, segSize, firstSegNo)
	for segNo := firstSegNo; ; segNo++ {
		if bounded && segNo > lastSegNo {
			break // the rest is preallocated or recycled tail — never WAL
		}
		f, err := openSegmentFile(walDir, segNo)
		if err != nil {
			break // gap — no more segments match any TLI
		}
		readPath := f.Name()
		b, readErr := os.ReadFile(readPath)
		_ = f.Close()
		if readErr != nil {
			return nil, fmt.Errorf("wal: read %s: %w", readPath, readErr)
		}
		if int64(len(b)) > segSize {
			return nil, fmt.Errorf("wal: segment %s too large: %d > %d", readPath, len(b), segSize)
		}
		stream = append(stream, b...)
		// Legacy lazy-grown last segment: shorter than segSize means
		// there is no next segment. Preallocated mode: full-size
		// segments continue until ENOENT. The EOS sentinel inside
		// the byte stream terminates record iteration in ReadAll.
		if int64(len(b)) < segSize {
			break
		}
	}
	return stream, nil
}
