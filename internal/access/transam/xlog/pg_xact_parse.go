package xlog

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/transam"
)

// M0131-S22: decoding the variable-length body of a real PostgreSQL
// xl_xact_commit / xl_xact_abort record.
//
// goopg's own commit records are the minimal shape (xact_time only, plus an
// optional empty invals chunk), so until S22 nothing had to walk the chunk
// chain. A real PG's records do not have that luxury: every commit made by a
// transaction that used a SAVEPOINT carries an XACT_XINFO_HAS_SUBXACTS chunk
// listing the subtransaction XIDs, and upstream's xact_redo_commit stamps the
// WHOLE tree — TransactionIdCommitTree(xid, parsed->nsubxacts,
// parsed->subxacts) at postgres/src/backend/access/transam/xact.c:6182 — not
// just the top-level XID. A recovery that stamps only the top leaves every
// subtransaction's clog slot Unknown, and initdb.Open's MarkUnknownAsAborted
// sweep then stamps them ABORTED: the committed transaction's
// after-the-savepoint rows silently vanish.
//
// The parse mirrors ParseCommitRecord / ParseAbortRecord (xact.c:5673-5799).
// Chunks appear in a fixed order and each is int32-aligned by construction
// ("All the individual data chunks should be sized to multiples of
// sizeof(int)", xact.h:236-239), so a plain sequential walk is exact.

const (
	// xactXinfoHasDbinfo is XACT_XINFO_HAS_DBINFO (xact.h:188): an
	// xl_xact_dbinfo{dbId, tsId} chunk follows.
	xactXinfoHasDbinfo uint32 = 1 << 0
	// xactXinfoHasSubxacts is XACT_XINFO_HAS_SUBXACTS (xact.h:189): an
	// xl_xact_subxacts{nsubxacts, subxacts[]} chunk follows.
	xactXinfoHasSubxacts uint32 = 1 << 1
	// xactXinfoHasRelfilelocators is XACT_XINFO_HAS_RELFILELOCATORS
	// (xact.h:190): an xl_xact_relfilelocators{nrels, xlocators[]} chunk
	// follows the subxacts chunk — the relations dropped at commit/abort.
	xactXinfoHasRelfilelocators uint32 = 1 << 2

	// sizeOfXactDbinfo is sizeof(xl_xact_dbinfo): dbId(4) + tsId(4).
	sizeOfXactDbinfo = 8
	// minSizeOfXactSubxacts is MinSizeOfXactSubxacts — the nsubxacts count
	// that precedes the flexible TransactionId array.
	minSizeOfXactSubxacts = 4

	// maxParsedSubxacts bounds the array goopg will allocate from a decoded
	// record. Upstream caps a commit record's subxact list at
	// PGPROC_MAX_CACHED_SUBXIDS-driven batching plus the overflow list, but the
	// count word is attacker-visible bytes as far as this decoder is concerned;
	// the reader has already CRC-checked them, so an implausible count means a
	// record shape goopg misparsed rather than corruption. Refusing loudly is
	// better than allocating from it.
	maxParsedSubxacts = 1 << 20
)

// XactParsed is the subset of PG's xl_xact_parsed_commit / xl_xact_parsed_abort
// that goopg's crash-recovery clog pass consumes.
type XactParsed struct {
	// Xinfo is the xl_xact_xinfo word, or 0 when XLOG_XACT_HAS_INFO is clear.
	Xinfo uint32
	// Subxacts are the subtransaction XIDs of the committing/aborting
	// transaction, in the record's order. Empty when the transaction used no
	// subtransactions (the common case).
	Subxacts []uint32
	// DroppedRels are the relations the transaction dropped (the
	// HAS_RELFILELOCATORS chunk), raw as PG wrote them. The WAL summarizer
	// sets their limit block to 0 (walsummarizer.c SummarizeXactRecord).
	DroppedRels []XactRelFileLocator
	// DroppedStats are the cumulative-statistics entries replay drops (the
	// HAS_DROPPED_STATS chunk, pgstat_execute_transactional_drops).
	DroppedStats []transam.XactStatsItem
	// TwophaseXid is the prepared transaction a COMMIT PREPARED / ABORT
	// PREPARED record finishes (XACT_XINFO_HAS_TWOPHASE, xl_xact_twophase),
	// or 0. M0149-0012.
	TwophaseXid uint32
	// HasOrigin, OriginLSN and OriginTimestamp are xl_xact_origin
	// (XACT_XINFO_HAS_ORIGIN): the remote transaction an apply worker's
	// commit or abort finished. Redo moves the record's origin to OriginLSN.
	// M0149-0056d.
	HasOrigin       bool
	OriginLSN       uint64
	OriginTimestamp int64
}

// XactRelFileLocator is a RelFileLocator as an xact record carries it.
type XactRelFileLocator struct {
	SpcOid, DbOid, RelNumber uint32
}

// ParseXactRecord decodes the main data of an RM_XACT_ID commit or abort record
// far enough to recover the subtransaction list. `info` is the raw
// XLogRecord.Info byte (op bits + XLOG_XACT_HAS_INFO); `mainData` is the
// record's main-data chunk.
//
// It is the caller's job to have established that the record IS a commit or an
// abort (info&XlogXactOpMask): xl_xact_commit and xl_xact_abort share this
// prefix and chunk order, but XLOG_XACT_ASSIGNMENT and XLOG_XACT_INVALIDATIONS
// have entirely different bodies and must never be handed here.
//
// A body that ends mid-chunk is an error, not a silent truncation — a partially
// decoded subxact list would stamp some of a transaction's subtransactions and
// leave the rest to be swept ABORTED, which is exactly the torn-transaction
// outcome S22 exists to prevent.
func ParseXactRecord(info uint8, mainData []byte) (XactParsed, error) {
	var out XactParsed
	if len(mainData) < minSizeOfXactCommit {
		return out, fmt.Errorf("wal: xact record main data is %d bytes, want >= %d (xact_time)",
			len(mainData), minSizeOfXactCommit)
	}
	// xact_time (TimestampTz, 8 bytes) — goopg has no use for it.
	data := mainData[minSizeOfXactCommit:]

	if info&xlogXactHasInfo != 0 {
		if len(data) < 4 {
			return out, fmt.Errorf("wal: xact record sets XLOG_XACT_HAS_INFO but carries no xinfo word")
		}
		out.Xinfo = binary.LittleEndian.Uint32(data[:4])
		data = data[4:]
	}
	if out.Xinfo&xactXinfoHasDbinfo != 0 {
		if len(data) < sizeOfXactDbinfo {
			return out, fmt.Errorf("wal: xact record xinfo has DBINFO but only %d bytes remain", len(data))
		}
		data = data[sizeOfXactDbinfo:]
	}
	if out.Xinfo&xactXinfoHasSubxacts != 0 {
		if len(data) < minSizeOfXactSubxacts {
			return out, fmt.Errorf("wal: xact record xinfo has SUBXACTS but only %d bytes remain", len(data))
		}
		n := int(int32(binary.LittleEndian.Uint32(data[:4])))
		data = data[minSizeOfXactSubxacts:]
		if n < 0 || n > maxParsedSubxacts {
			return out, fmt.Errorf("wal: xact record declares %d subxacts, refusing to decode", n)
		}
		if len(data) < n*4 {
			return out, fmt.Errorf("wal: xact record declares %d subxacts but only %d bytes remain", n, len(data))
		}
		out.Subxacts = make([]uint32, n)
		for i := 0; i < n; i++ {
			out.Subxacts[i] = binary.LittleEndian.Uint32(data[i*4 : i*4+4])
		}
		data = data[n*4:]
	}
	if out.Xinfo&xactXinfoHasRelfilelocators != 0 {
		if len(data) < 4 {
			return out, fmt.Errorf("wal: xact record xinfo has RELFILELOCATORS but only %d bytes remain", len(data))
		}
		n := int(int32(binary.LittleEndian.Uint32(data[:4])))
		data = data[4:]
		if n < 0 || n > maxParsedSubxacts {
			return out, fmt.Errorf("wal: xact record declares %d dropped relations, refusing to decode", n)
		}
		if len(data) < n*sizeOfRelFileLocator {
			return out, fmt.Errorf("wal: xact record declares %d dropped relations but only %d bytes remain", n, len(data))
		}
		out.DroppedRels = make([]XactRelFileLocator, n)
		for i := 0; i < n; i++ {
			b := data[i*sizeOfRelFileLocator:]
			out.DroppedRels[i] = XactRelFileLocator{
				SpcOid:    binary.LittleEndian.Uint32(b[0:4]),
				DbOid:     binary.LittleEndian.Uint32(b[4:8]),
				RelNumber: binary.LittleEndian.Uint32(b[8:12]),
			}
		}
		data = data[n*sizeOfRelFileLocator:]
	}
	// ParseCommitRecord / ParseAbortRecord (xactdesc.c) continue with the
	// dropped-stats items, then — commit records only — the invalidation
	// messages, then the two-phase xid. M0149-0012.
	if out.Xinfo&xactXinfoHasDroppedStats != 0 {
		if len(data) < 4 {
			return out, fmt.Errorf("wal: xact record xinfo has DROPPED_STATS but only %d bytes remain", len(data))
		}
		n := int(int32(binary.LittleEndian.Uint32(data[:4])))
		data = data[4:]
		if n < 0 || n > maxParsedSubxacts || len(data) < n*sizeOfXactStatsItem {
			return out, fmt.Errorf("wal: xact record declares %d dropped stats items but only %d bytes remain", n, len(data))
		}
		out.DroppedStats = make([]transam.XactStatsItem, n)
		for i := 0; i < n; i++ {
			b := data[i*sizeOfXactStatsItem:]
			out.DroppedStats[i] = transam.XactStatsItem{
				Kind:  int32(binary.LittleEndian.Uint32(b[0:4])),
				DBOid: binary.LittleEndian.Uint32(b[4:8]),
				ObjID: uint64(binary.LittleEndian.Uint32(b[8:12])) | uint64(binary.LittleEndian.Uint32(b[12:16]))<<32,
			}
		}
		data = data[n*sizeOfXactStatsItem:]
	}
	op := info & xlogXactOpMask
	isCommit := op == xlogXactCommit || op == xlogXactCommitPrepared
	if isCommit && out.Xinfo&xactXinfoHasInvals != 0 {
		if len(data) < 4 {
			return out, fmt.Errorf("wal: xact record xinfo has INVALS but only %d bytes remain", len(data))
		}
		n := int(int32(binary.LittleEndian.Uint32(data[:4])))
		data = data[4:]
		if n < 0 || n > maxParsedSubxacts || len(data) < n*sizeOfSharedInvalMsg {
			return out, fmt.Errorf("wal: xact record declares %d invalidation messages but only %d bytes remain", n, len(data))
		}
		data = data[n*sizeOfSharedInvalMsg:]
	}
	if out.Xinfo&xactXinfoHasTwophase != 0 {
		if len(data) < 4 {
			return out, fmt.Errorf("wal: xact record xinfo has TWOPHASE but only %d bytes remain", len(data))
		}
		out.TwophaseXid = binary.LittleEndian.Uint32(data[:4])
		data = data[4:]
		if out.Xinfo&xactXinfoHasGID != 0 {
			nul := bytes.IndexByte(data, 0)
			if nul < 0 {
				return out, fmt.Errorf("wal: xact record xinfo has GID but no terminator in %d bytes", len(data))
			}
			data = data[nul+1:]
		}
	}
	// No alignment is guaranteed from here on (ParseCommitRecord).
	if out.Xinfo&xactXinfoHasOrigin != 0 {
		if len(data) < 16 {
			return out, fmt.Errorf("wal: xact record xinfo has ORIGIN but only %d bytes remain", len(data))
		}
		out.HasOrigin = true
		out.OriginLSN = binary.LittleEndian.Uint64(data[0:8])
		out.OriginTimestamp = int64(binary.LittleEndian.Uint64(data[8:16]))
	}
	return out, nil
}

const (
	xactXinfoHasTwophase     = 1 << 4 // XACT_XINFO_HAS_TWOPHASE
	xactXinfoHasGID          = 1 << 7 // XACT_XINFO_HAS_GID
	xactXinfoHasDroppedStats = 1 << 8 // XACT_XINFO_HAS_DROPPED_STATS
	sizeOfXactStatsItem      = 16     // sizeof(xl_xact_stats_item)
	sizeOfSharedInvalMsg     = 16     // sizeof(SharedInvalidationMessage)
)
