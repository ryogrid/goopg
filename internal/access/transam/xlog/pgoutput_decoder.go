// pgoutput message decoder for the M0008 apply worker.
//
// Inverse of `internal/wal/pgoutput.go::PgOutput`'s encoder. Reads
// one pgoutput v1 message off a byte slice and returns a typed
// event the apply worker can dispatch on. See
// docs/design/0008-0004-apply-worker-and-tablesync.md.
//
// The byte shapes mirror upstream PG's `logicalrep_read_*` family
// in postgres/src/backend/replication/logical/proto.c.

package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/storage"
)

// ErrTruncatedMessage is returned when a pgoutput payload ends
// before the per-kind shape's required bytes are present.
var ErrTruncatedMessage = errors.New("pgoutput: truncated message")

// DecodedMessage is one parsed pgoutput v1 wire message. Kind
// discriminates which fields are populated.
type DecodedMessage struct {
	Kind byte

	// Begin / Commit fields.
	XID        storage.TransactionID
	CommitLSN  uint64
	EndLSN     uint64
	CommitTime uint64

	// Relation field — populated for kind == 'R'.
	Relation *DecodedRelation

	// Type fields — populated for kind == 'Y' (logicalrep_write_typ): the
	// publisher's pg_type OID, namespace ("" for pg_catalog) and type name
	// of a non-built-in column type, sent before the Relation message
	// that uses it. M0149-0046g.
	TypeOID       uint32
	TypeNamespace string
	TypeName      string

	// Insert / Delete fields.
	RelOID   uint32
	NewTuple []DecodedColumn // populated for 'I'
	OldTuple []DecodedColumn // populated for 'D' / 'U'

	// Truncate fields — populated for kind == 'T'. TruncateRels
	// holds the publisher OIDs of every relation in the TRUNCATE
	// statement (a single TRUNCATE may target many tables);
	// TruncateOption is the upstream option-bit byte (bit 0
	// CASCADE, bit 1 RESTART IDENTITY) — the apply worker uses
	// this to mirror upstream's `apply_handle_truncate` policy.
	TruncateRels   []uint32
	TruncateOption byte

	// Stream fields (DecodeMessageInStream; M0149-0063b). XID carries the
	// stream's xid for 'S' / 'c' / 'A' and the (sub)transaction xid of a
	// change message inside a stream; FirstSegment is 'S''s first_segment;
	// SubXID, AbortLSN and AbortTime are 'A''s (the last two only under
	// streaming = parallel).
	FirstSegment bool
	SubXID       storage.TransactionID
	AbortLSN     uint64
	AbortTime    uint64
	// Raw, for a change message read inside a stream, is the message
	// without its xid — what a subscriber spools until the stream commits
	// (handle_streamed_transaction → stream_write_change).
	Raw []byte

	// Message fields — populated for kind == 'M'. MessageTransactional is
	// bit zero of the protocol flags byte. MessageLSN is independent of a
	// transaction's commit LSN: non-transactional messages are delivered at
	// their own WAL position.
	MessageTransactional bool
	MessageLSN           uint64
	MessagePrefix        string
	MessagePayload       []byte

	// Two-phase fields (b / P / K / r; M0149-0068b): GID, the prepare's
	// start (PrepareLSN) and end (PrepareEndLSN) and time. EndLSN is the
	// message's end_lsn; CommitLSN / CommitTime are K's commit and r's
	// rollback position / time.
	GID           string
	PrepareLSN    uint64
	PrepareEndLSN uint64
	PrepareTime   uint64
}

// DecodedRelation is the parsed `R` message body.
type DecodedRelation struct {
	OID       uint32
	Schema    string
	Name      string
	Replident byte
	Columns   []DecodedAttr
}

// DecodedAttr is one per-column entry in a Relation message.
type DecodedAttr struct {
	Flags   byte
	Name    string
	TypeOID uint32
	TypeMod int32
}

// DecodedColumn is one tuple-body column entry. Status is one
// of pgoColNull ('n'), pgoColText ('t'), or upstream's
// "unchanged TOAST" ('u'). Bytes is empty for 'n' / 'u'.
type DecodedColumn struct {
	Status byte
	Bytes  []byte
}

// DecodeMessage parses one pgoutput message off `payload`. The
// kind byte at `payload[0]` selects the per-kind parser. Errors
// are returned for short payloads, unknown kinds, or
// out-of-bounds field reads.
func DecodeMessage(payload []byte) (*DecodedMessage, error) {
	if len(payload) < 1 {
		return nil, fmt.Errorf("%w: empty payload", ErrTruncatedMessage)
	}
	kind := payload[0]
	r := &reader{buf: payload[1:]}
	out := &DecodedMessage{Kind: kind}
	switch kind {
	case pgoBegin:
		// kind | final_lsn(8) | commit_time(8) | xid(4) = 21
		lsn, err := r.u64()
		if err != nil {
			return nil, err
		}
		ts, err := r.u64()
		if err != nil {
			return nil, err
		}
		xid, err := r.u32()
		if err != nil {
			return nil, err
		}
		out.CommitLSN = lsn
		out.CommitTime = ts
		out.XID = storage.TransactionID(xid)
		return out, nil
	case pgoBeginPrepare, pgoPrepare, pgoCommitPrepared, pgoRollbackPrepared, pgoStreamPrepare:
		return decodeTwoPhaseMessage(r, out)
	case pgoOrigin:
		// ORIGIN (logicalrep_write_origin): origin_lsn, origin name — sent
		// before the changes of a transaction that came from a
		// replication origin. M0149-0069.
		lsn, err := r.u64()
		if err != nil {
			return nil, err
		}
		name, err := r.cstring()
		if err != nil {
			return nil, err
		}
		out.MessageLSN, out.MessagePrefix = lsn, name
		return out, nil
	case pgoCommit:
		// kind | flags(1) | commit_lsn(8) | end_lsn(8) | commit_time(8) = 26
		if _, err := r.u8(); err != nil {
			return nil, err
		}
		commitLSN, err := r.u64()
		if err != nil {
			return nil, err
		}
		endLSN, err := r.u64()
		if err != nil {
			return nil, err
		}
		ts, err := r.u64()
		if err != nil {
			return nil, err
		}
		out.CommitLSN = commitLSN
		out.EndLSN = endLSN
		out.CommitTime = ts
		return out, nil
	case pgoRelation:
		rel, err := decodeRelation(r)
		if err != nil {
			return nil, err
		}
		out.Relation = rel
		out.RelOID = rel.OID
		return out, nil
	case pgoInsert:
		oid, err := r.u32()
		if err != nil {
			return nil, err
		}
		action, err := r.u8()
		if err != nil {
			return nil, err
		}
		if action != 'N' {
			return nil, fmt.Errorf("pgoutput: insert action=%q want N", action)
		}
		cols, err := decodeTupleBody(r)
		if err != nil {
			return nil, err
		}
		out.RelOID = oid
		out.NewTuple = cols
		return out, nil
	case pgoDelete:
		oid, err := r.u32()
		if err != nil {
			return nil, err
		}
		action, err := r.u8()
		if err != nil {
			return nil, err
		}
		if action != 'K' && action != 'O' {
			return nil, fmt.Errorf("pgoutput: delete action=%q want K or O", action)
		}
		cols, err := decodeTupleBody(r)
		if err != nil {
			return nil, err
		}
		out.RelOID = oid
		out.OldTuple = cols
		return out, nil
	case pgoUpdate:
		// 'U' | rel_oid(4) | ['K'|'O' + OldTupleData]? | 'N' | NewTupleData
		//
		// Upstream omits the old-tuple section entirely when the
		// row's REPLICA IDENTITY is DEFAULT and no replica-identity
		// columns were changed by the update (logicalrep_write_update
		// in proto.c: writes 'O' only for REPLICA IDENTITY FULL, 'K'
		// only when key columns were modified, neither otherwise).
		// In that case the byte after rel_oid is 'N' directly.
		oid, err := r.u32()
		if err != nil {
			return nil, err
		}
		marker, err := r.u8()
		if err != nil {
			return nil, err
		}
		var oldCols []DecodedColumn
		if marker == 'K' || marker == 'O' {
			oldCols, err = decodeTupleBody(r)
			if err != nil {
				return nil, err
			}
			marker, err = r.u8()
			if err != nil {
				return nil, err
			}
		}
		if marker != 'N' {
			return nil, fmt.Errorf("pgoutput: update new-tuple type=%q want N (after optional K/O)", marker)
		}
		newCols, err := decodeTupleBody(r)
		if err != nil {
			return nil, err
		}
		out.RelOID = oid
		out.OldTuple = oldCols
		out.NewTuple = newCols
		return out, nil
	case pgoType:
		// 'Y' | type_oid(4) | nspname(NUL) | typname(NUL)
		// (logicalrep_write_typ, proto.c; the xid field exists only while
		// streaming an in-progress transaction, which this decoder does
		// not negotiate).
		oid, err := r.u32()
		if err != nil {
			return nil, err
		}
		nsp, err := r.cstring()
		if err != nil {
			return nil, err
		}
		name, err := r.cstring()
		if err != nil {
			return nil, err
		}
		out.TypeOID = oid
		out.TypeNamespace = nsp
		out.TypeName = name
		return out, nil
	case pgoMessage:
		// 'M' | flags(1) | lsn(8) | prefix(NUL) | size(4) | payload.
		// Protocol v1 has no xid field; v2 adds it only while streaming an
		// in-progress transaction.
		flags, err := r.u8()
		if err != nil {
			return nil, err
		}
		lsn, err := r.u64()
		if err != nil {
			return nil, err
		}
		prefix, err := r.cstring()
		if err != nil {
			return nil, err
		}
		ln, err := r.u32()
		if err != nil {
			return nil, err
		}
		payload, err := r.bytes(int(ln))
		if err != nil {
			return nil, err
		}
		out.MessageTransactional = flags&0x01 != 0
		out.MessageLSN = lsn
		out.MessagePrefix = prefix
		out.MessagePayload = payload
		return out, nil
	case pgoTruncate:
		// 'T' | nrelids(4) | option_bits(1) | relids(4*nrelids)
		// See upstream `logicalrep_write_truncate` in proto.c.
		// nrelids must be > 0 in well-formed messages (the publisher
		// only emits 'T' when at least one published relation is
		// affected) but the apply worker tolerates an empty list as
		// a no-op rather than rejecting the frame.
		nrelids, err := r.u32()
		if err != nil {
			return nil, err
		}
		option, err := r.u8()
		if err != nil {
			return nil, err
		}
		rels := make([]uint32, 0, nrelids)
		for i := uint32(0); i < nrelids; i++ {
			rel, err := r.u32()
			if err != nil {
				return nil, err
			}
			rels = append(rels, rel)
		}
		out.TruncateRels = rels
		out.TruncateOption = option
		return out, nil
	}
	return nil, fmt.Errorf("pgoutput: unknown message kind %q", kind)
}

func decodeRelation(r *reader) (*DecodedRelation, error) {
	oid, err := r.u32()
	if err != nil {
		return nil, err
	}
	schema, err := r.cstring()
	if err != nil {
		return nil, err
	}
	name, err := r.cstring()
	if err != nil {
		return nil, err
	}
	replident, err := r.u8()
	if err != nil {
		return nil, err
	}
	natts, err := r.u16()
	if err != nil {
		return nil, err
	}
	cols := make([]DecodedAttr, natts)
	for i := range cols {
		flags, err := r.u8()
		if err != nil {
			return nil, err
		}
		colName, err := r.cstring()
		if err != nil {
			return nil, err
		}
		typOID, err := r.u32()
		if err != nil {
			return nil, err
		}
		typMod, err := r.u32()
		if err != nil {
			return nil, err
		}
		cols[i] = DecodedAttr{
			Flags:   flags,
			Name:    colName,
			TypeOID: typOID,
			TypeMod: int32(typMod),
		}
	}
	return &DecodedRelation{
		OID:       oid,
		Schema:    schema,
		Name:      name,
		Replident: replident,
		Columns:   cols,
	}, nil
}

func decodeTupleBody(r *reader) ([]DecodedColumn, error) {
	natts, err := r.u16()
	if err != nil {
		return nil, err
	}
	cols := make([]DecodedColumn, natts)
	for i := range cols {
		status, err := r.u8()
		if err != nil {
			return nil, err
		}
		switch status {
		case pgoColNull, 'u':
			cols[i] = DecodedColumn{Status: status}
		case pgoColText, 'b':
			// 't' text or 'b' binary (LOGICALREP_COLUMN_BINARY): both are
			// a length-prefixed value.
			ln, err := r.u32()
			if err != nil {
				return nil, err
			}
			body, err := r.bytes(int(ln))
			if err != nil {
				return nil, err
			}
			cols[i] = DecodedColumn{Status: status, Bytes: body}
		default:
			return nil, fmt.Errorf("pgoutput: unknown column status %q", status)
		}
	}
	return cols, nil
}

// reader is a tiny big-endian field cursor over a byte slice.
type reader struct {
	buf []byte
	off int
}

func (r *reader) need(n int) error {
	if r.off+n > len(r.buf) {
		return fmt.Errorf("%w: need %d bytes at offset %d, have %d", ErrTruncatedMessage, n, r.off, len(r.buf)-r.off)
	}
	return nil
}

func (r *reader) u8() (byte, error) {
	if err := r.need(1); err != nil {
		return 0, err
	}
	b := r.buf[r.off]
	r.off++
	return b, nil
}

func (r *reader) u16() (uint16, error) {
	if err := r.need(2); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint16(r.buf[r.off:])
	r.off += 2
	return v, nil
}

func (r *reader) u32() (uint32, error) {
	if err := r.need(4); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint32(r.buf[r.off:])
	r.off += 4
	return v, nil
}

func (r *reader) u64() (uint64, error) {
	if err := r.need(8); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint64(r.buf[r.off:])
	r.off += 8
	return v, nil
}

func (r *reader) bytes(n int) ([]byte, error) {
	if err := r.need(n); err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, r.buf[r.off:r.off+n])
	r.off += n
	return out, nil
}

func (r *reader) cstring() (string, error) {
	for i := r.off; i < len(r.buf); i++ {
		if r.buf[i] == 0 {
			out := string(r.buf[r.off:i])
			r.off = i + 1
			return out, nil
		}
	}
	return "", fmt.Errorf("%w: unterminated C string at offset %d", ErrTruncatedMessage, r.off)
}

// Stream message kinds (logicalrep_write_stream_*).
const (
	pgoStreamStartKind  = 'S'
	pgoStreamStopKind   = 'E'
	pgoStreamCommitKind = 'c'
	pgoStreamAbortKind  = 'A'
)

// IsStreamedChangeKind reports whether a message kind carries an xid after
// its kind byte when sent inside a stream segment (logicalrep_write_insert
// and its siblings with a valid xid).
func IsStreamedChangeKind(kind byte) bool {
	switch kind {
	case pgoRelation, pgoType, pgoInsert, pgoUpdate, pgoDelete, pgoTruncate, pgoMessage:
		return true
	}
	return false
}

// DecodeMessageInStream is DecodeMessage for a stream-capable (protocol
// >= 2) subscription: it parses the stream messages — 'S' xid
// first_segment, 'E', 'c' xid flags commit_lsn end_lsn commit_time, 'A' xid
// subxid [abort_lsn abort_time when abortInfo] — and, when inStream, reads
// the xid a change message carries after its kind byte into XID before
// decoding the rest as usual (logicalrep_read_stream_*). M0149-0063b.
func DecodeMessageInStream(payload []byte, inStream, abortInfo bool) (*DecodedMessage, error) {
	if len(payload) < 1 {
		return nil, fmt.Errorf("%w: empty payload", ErrTruncatedMessage)
	}
	kind := payload[0]
	r := &reader{buf: payload[1:]}
	out := &DecodedMessage{Kind: kind}
	switch kind {
	case pgoStreamStartKind:
		xid, err := r.u32()
		if err != nil {
			return nil, err
		}
		first, err := r.u8()
		if err != nil {
			return nil, err
		}
		out.XID, out.FirstSegment = storage.TransactionID(xid), first == 1
		return out, nil
	case pgoStreamStopKind:
		return out, nil
	case pgoStreamCommitKind:
		xid, err := r.u32()
		if err != nil {
			return nil, err
		}
		if _, err := r.u8(); err != nil { // flags
			return nil, err
		}
		commitLSN, err := r.u64()
		if err != nil {
			return nil, err
		}
		endLSN, err := r.u64()
		if err != nil {
			return nil, err
		}
		ts, err := r.u64()
		if err != nil {
			return nil, err
		}
		out.XID, out.CommitLSN, out.EndLSN, out.CommitTime = storage.TransactionID(xid), commitLSN, endLSN, ts
		return out, nil
	case pgoStreamAbortKind:
		xid, err := r.u32()
		if err != nil {
			return nil, err
		}
		subxid, err := r.u32()
		if err != nil {
			return nil, err
		}
		out.XID, out.SubXID = storage.TransactionID(xid), storage.TransactionID(subxid)
		if abortInfo {
			if out.AbortLSN, err = r.u64(); err != nil {
				return nil, err
			}
			if out.AbortTime, err = r.u64(); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	if inStream && IsStreamedChangeKind(kind) {
		if len(payload) < 5 {
			return nil, fmt.Errorf("%w: streamed %q without xid", ErrTruncatedMessage, kind)
		}
		xid := binary.BigEndian.Uint32(payload[1:5])
		inner := make([]byte, 0, len(payload)-4)
		inner = append(inner, kind)
		inner = append(inner, payload[5:]...)
		m, err := DecodeMessage(inner)
		if err != nil {
			return nil, err
		}
		m.XID = storage.TransactionID(xid)
		m.Raw = inner
		return m, nil
	}
	return DecodeMessage(payload)
}

// decodeTwoPhaseMessage parses begin_prepare / prepare / commit_prepared /
// rollback_prepared (proto.c logicalrep_read_begin_prepare /
// _prepare_common / _commit_prepared / _rollback_prepared). M0149-0068b.
func decodeTwoPhaseMessage(r *reader, out *DecodedMessage) (*DecodedMessage, error) {
	if out.Kind != pgoBeginPrepare {
		if _, err := r.u8(); err != nil { // flags
			return nil, err
		}
	}
	// Two LSNs: prepare / commit / prepare_end, then end_lsn.
	var lsns [2]uint64
	for i := range lsns {
		v, err := r.u64()
		if err != nil {
			return nil, err
		}
		lsns[i] = v
	}
	t1, err := r.u64()
	if err != nil {
		return nil, err
	}
	var t2 uint64
	if out.Kind == pgoRollbackPrepared {
		if t2, err = r.u64(); err != nil {
			return nil, err
		}
	}
	xid, err := r.u32()
	if err != nil {
		return nil, err
	}
	gid, err := r.cstring()
	if err != nil {
		return nil, err
	}
	out.XID, out.GID = storage.TransactionID(xid), gid
	switch out.Kind {
	case pgoBeginPrepare, pgoPrepare, pgoStreamPrepare:
		out.PrepareLSN, out.EndLSN, out.PrepareTime = lsns[0], lsns[1], t1
	case pgoCommitPrepared:
		out.CommitLSN, out.EndLSN, out.CommitTime = lsns[0], lsns[1], t1
	case pgoRollbackPrepared:
		out.PrepareEndLSN, out.EndLSN, out.PrepareTime, out.CommitTime = lsns[0], lsns[1], t1, t2
	}
	return out, nil
}
