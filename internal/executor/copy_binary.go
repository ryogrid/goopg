package executor

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/adt/fixedgeo"
)

// COPY BINARY format (PostgreSQL wire protocol):
//
//   Header  (19 bytes): 11-byte signature + int32 flags + int32 ext-area-len
//   Per row (variable): int16 fieldCount, then per field int32 len (-1=NULL) + bytes
//   Trailer (2 bytes):  int16 = -1
//
// Upstream references:
//   postgres/src/backend/commands/copyto.c     — writer
//   postgres/src/backend/commands/copyfromparse.c — parser

// copyBinarySignature is the 11-byte magic from the PostgreSQL source.
var copyBinarySignature = []byte("PGCOPY\n\377\r\n\000")

// CopyBinaryHeader returns the 19-byte PGCOPY binary header.
func CopyBinaryHeader() []byte {
	hdr := make([]byte, 19)
	copy(hdr, copyBinarySignature)
	// flags int32 = 0 (no OID)
	// extension area length int32 = 0
	return hdr
}

// AppendCopyBinaryRow encodes one row into binary COPY format and
// appends it to dst. Caller owns dst; returned slice may alias dst.
func AppendCopyBinaryRow(dst []byte, row Row, cols []catalog.Column) ([]byte, error) {
	if len(row) != len(cols) {
		return nil, fmt.Errorf("binary COPY: %d cols vs %d datums", len(cols), len(row))
	}
	dst = appendInt16(dst, int16(len(cols)))
	for i, col := range cols {
		d := row[i]
		if d.IsNull() {
			dst = appendInt32(dst, -1)
			continue
		}
		payload, err := datumToCopyBinary(col.Type, d)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", col.Name, err)
		}
		dst = appendInt32(dst, int32(len(payload)))
		dst = append(dst, payload...)
	}
	return dst, nil
}

// AppendCopyBinaryTrailer appends the two-byte binary COPY trailer
// (int16 = -1) to dst and returns the extended slice.
func AppendCopyBinaryTrailer(dst []byte) []byte {
	return appendInt16(dst, -1)
}

// ParseCopyBinaryHeader is ReceiveCopyBinaryHeader: it returns the length of the
// header with its extension, or 0 if data does not have all of it yet.
func ParseCopyBinaryHeader(data []byte) (int, error) {
	bad := func(message string) (int, error) { return 0, &ExecError{Code: "22P04", Message: message} }
	signature := copyBinarySignature[:]
	if !bytes.HasPrefix(data, signature[:min(len(data), len(signature))]) {
		return bad("COPY file signature not recognized")
	}
	rest := data[min(len(data), len(signature)):]
	if len(rest) < 4 {
		return 0, nil
	}
	flags := binary.BigEndian.Uint32(rest)
	if flags&(1<<16) != 0 {
		return bad("invalid COPY file header (WITH OIDS)")
	}
	if flags>>16 != 0 {
		return bad("unrecognized critical flags in COPY file header")
	}
	if len(rest) < 8 {
		return 0, nil
	}
	extension := int32(binary.BigEndian.Uint32(rest[4:]))
	if extension < 0 {
		return bad("invalid COPY file header (missing length)")
	}
	if len(rest)-8 < int(extension) {
		return 0, nil
	}
	return len(signature) + 8 + int(extension), nil
}

// ParseCopyBinaryRows parses all complete binary COPY rows from data
// and returns them. data must start at the first row (after the header).
//
// Returns (rows, trailerFound, bytesConsumed, error). trailerFound is
// true when the int16(-1) trailer was present in data. A row that is not
// complete is not consumed, so that the caller parses it again with the rest.
func ParseCopyBinaryRows(data []byte, cols []catalog.Column) (rows []Row, trailerFound bool, consumed int, err error) {
	pos := 0
	for pos < len(data) {
		start := pos
		if pos+2 > len(data) {
			break // incomplete int16 — wait for more data
		}
		fieldCount := int16(binary.BigEndian.Uint16(data[pos:]))
		if fieldCount == -1 {
			pos += 2
			return rows, true, pos, nil
		}
		if int(fieldCount) != len(cols) {
			return nil, false, 0, &ExecError{Code: "22P04", Message: fmt.Sprintf("row field count is %d, expected %d", fieldCount, len(cols))}
		}
		pos += 2
		row := make(Row, fieldCount)
		for i := range row {
			if pos+4 > len(data) {
				return rows, false, start, nil
			}
			length := int32(binary.BigEndian.Uint32(data[pos:]))
			pos += 4
			if length == -1 {
				row[i] = NullDatum
				continue
			}
			if length < 0 {
				return nil, false, 0, &ExecError{Code: "22P04", Message: "invalid field size"}
			}
			if pos+int(length) > len(data) {
				return rows, false, start, nil
			}
			payload := data[pos : pos+int(length)]
			pos += int(length)
			d, err := copyBinaryToDatum(cols[i].Type, payload)
			if err != nil {
				var ee *ExecError
				if errors.As(err, &ee) {
					// A receive function's own SQLSTATE and message reach
					// the client as PG reports them.
					return nil, false, 0, err
				}
				return nil, false, 0, fmt.Errorf("column %q: %w", cols[i].Name, err)
			}
			row[i] = d
		}
		rows = append(rows, row)
	}
	return rows, false, pos, nil
}

// tzDispLimitSecs mirrors upstream TZDISP_LIMIT
// ((MAX_TZDISP_HOUR + 1) * SECS_PER_HOUR = 16 h, postgres/src/include/
// datatype/timestamp.h:143-144) — the sanity bound timetz_recv applies to a
// received GMT displacement.
const tzDispLimitSecs = int32(16 * 60 * 60)

// jsonbBinaryVersion is the one-byte format version jsonb_send writes ahead of
// the JSON text and jsonb_recv insists on — `int version = 1` in both
// (postgres/src/backend/utils/adt/jsonb.c:93, :128). It is the ONLY structural
// difference between the `json` and `jsonb` binary wire formats.
const jsonbBinaryVersion = byte(1)

// isValidJSONText reports whether s is a single well-formed JSON value, which is
// the check jsonb_from_cstring performs on the text jsonb_recv extracts. The
// decoder is configured exactly as evalJSONArrow's (UseNumber, so a number never
// round-trips through float64), and the trailing-token check is what makes
// `{} {}` invalid — encoding/json's Decode stops at the end of the first value,
// while PG's parser requires the whole string to be one value.
func isValidJSONText(s string) bool {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return false
	}
	return !dec.More() && dec.Decode(&v) == io.EOF
}

// --- type-specific binary encoders ---

func datumToCopyBinary(t catalog.Type, d Datum) ([]byte, error) {
	if t.IsArray {
		return arraySendBinary(t, d)
	}
	if isHstoreTypeName(t.Name) {
		s, ok := datumAsString(d)
		if !ok {
			return nil, fmt.Errorf("expected string for hstore, got kind %d", d.Kind)
		}
		return hstoreSend(s)
	}
	switch t.Name {
	case "point", "lseg", "box", "line", "circle", "tid":
		// point_send / lseg_send / box_send / line_send / circle_send /
		// tidsend (geo_ops.c, tid.c): the struct fields big-endian. Before
		// this arm the default shipped the canonical TEXT. M0149-0001k4.
		s, err := coerceTextLikeDatum(t, d)
		if err != nil {
			return nil, err
		}
		return fixedgeo.Send(t.Name, s)
	case "money":
		// cash_send (cash.c): pq_sendint64 of the Cash count. M0149-0001k4.
		c, err := moneyCents(d)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, uint64(c))
		return b, nil
	case "int2", "smallint", "smallserial", "serial2":
		// M0119-0006 (52nd slice): before this arm `int2` fell through to the
		// default's KindInt escape and shipped EIGHT big-endian bytes where
		// upstream int2send (postgres/src/backend/utils/adt/int.c:98 —
		// pq_sendint16) ships exactly two, so every binary COPY of a smallint
		// column produced a stream a real PG client rejects with "incorrect
		// binary data format" (CopyReadBinaryAttribute's pq_getmsgend,
		// postgres/src/backend/commands/copyfromparse.c). The range check
		// mirrors the heap int2 encode arm (codec.go) rather than truncating:
		// PG can never hold an out-of-range int2 Datum, so a value that is out
		// of range here is goopg-side corruption and deserves 22003, not a
		// silent wrap.
		if d.Kind != KindInt {
			return nil, fmt.Errorf("expected int, got kind %d", d.Kind)
		}
		if d.Int < -32768 || d.Int > 32767 {
			return nil, &ExecError{Code: "22003",
				Message: fmt.Sprintf("value %q is out of range for type smallint", strings.TrimSpace(d.Format()))}
		}
		b := make([]byte, 2)
		binary.BigEndian.PutUint16(b, uint16(int16(d.Int)))
		return b, nil
	case "int4", "integer", "int", "serial", "serial4":
		if d.Kind != KindInt {
			return nil, fmt.Errorf("expected int, got kind %d", d.Kind)
		}
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(int32(d.Int)))
		return b, nil
	case "int8", "bigint", "bigserial", "serial8":
		if d.Kind != KindInt {
			return nil, fmt.Errorf("expected int, got kind %d", d.Kind)
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, uint64(d.Int))
		return b, nil
	case "float4", "real":
		// M0119-0006 (53rd slice): before this arm a float column fell through to
		// the default, which for goopg's float Datum (KindNumeric/KindString —
		// there is no float Kind, see pgFloatFromDatum) ships the TEXT of the
		// value under FORMAT binary. Upstream float4send
		// (postgres/src/backend/utils/adt/float.c:350) is pq_sendfloat4, i.e. the
		// IEEE-754 bits reinterpreted as a uint32 and sent big-endian
		// (postgres/src/backend/libpq/pqformat.c:252) — 4 bytes, no text.
		f, err := pgFloatFromDatum(d, 32)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, math.Float32bits(float32(f)))
		return b, nil
	case "float8", "double precision", "double", "float":
		// Sibling of the "float4" arm; float8send is pq_sendfloat8 (float.c:567),
		// the 8-byte big-endian IEEE-754 image. The accepted spellings match the
		// heap "float8" encode arm in codec.go, including the bare `float`
		// (PG's float = float8) that goopg stores verbatim as a declared name.
		f, err := pgFloatFromDatum(d, 64)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, math.Float64bits(f))
		return b, nil
	case "oid", "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation", "regnamespace", "regoper", "regoperator", "regconfig", "regdictionary", "cid":
		// M0119-0006 (54th slice): before this arm an `oid` column fell through
		// to the default's KindInt escape and shipped EIGHT big-endian bytes.
		// Upstream oidsend (postgres/src/backend/utils/adt/oid.c:71) is
		// pq_sendint32 — exactly four — so every binary COPY of an oid column
		// produced a stream a real PG client rejects with "incorrect binary data
		// format" (CopyReadBinaryAttribute's pq_getmsgend). The reg* family and
		// cid share the arm because regclasssend/regtypesend/regproceduresend/
		// regprocsend/regrolesend/regcollationsend/cidsend are ALL oidsend
		// upstream — pq_sendint32 over the 4-byte OID — the same pairing the heap
		// codec already uses (Hard-won Rule #2). M0119-0006 (reg* family + cid
		// 4-byte storage, 67th slice regrole/regcollation).
		v, err := regIdentifierOIDFromDatum(d, t.Name)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, v)
		return b, nil
	case "xid":
		// xidsend (postgres/src/backend/utils/adt/xid.c:67) is pq_sendint32 over
		// the 4-byte TransactionId — same width and same default-arm bug as oid.
		v, err := pgUnsignedIDFromDatum(d, "xid", 32)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(v))
		return b, nil
	case "xid8":
		// xid8send (xid.c:225) is pq_sendint64 over the FullTransactionId. The
		// default arm happened to ship the right EIGHT bytes for this one type,
		// which is why the divergence hid here and surfaced on the heap side
		// instead (see the "xid8" arm of encodeValuePG). Naming it explicitly is
		// what makes the two twins provably agree rather than coincidentally.
		v, err := pgUnsignedIDFromDatum(d, "xid8", 64)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, v)
		return b, nil
	case "tsvector":
		v, err := tsearch.ParseVector(d.StringValue())
		if err != nil {
			return nil, tsError(err, 0)
		}
		return v.Send(), nil
	case "tsquery":
		q, err := tsearch.ParseQuery(d.StringValue(), nil)
		if err != nil {
			return nil, tsError(err, 0)
		}
		return q.Send(), nil
	case "uuid":
		// uuid_send (postgres/src/backend/utils/adt/uuid.c:192) is
		// pq_sendbytes(uuid->data, UUID_LEN) — the raw 16 bytes, which is
		// byte-for-byte what the heap already stores since the uuid arm of
		// encodeValuePG stopped storing text. Before this arm the default shipped
		// the 36-character canonical TEXT under FORMAT binary; unlike the float
		// case that is not silent corruption (36 != 16, so uuid_recv's
		// pq_getmsgbytes fails) but it is still a stream no PG client can read.
		if d.Kind != KindString {
			return nil, fmt.Errorf("expected string for uuid, got kind %d", d.Kind)
		}
		s := d.StringValue()
		if !isValidUUIDStr(s) {
			return nil, &ExecError{Code: "22P02",
				Message: fmt.Sprintf("invalid input syntax for type uuid: \"%s\"", s)}
		}
		raw, ok := uuidBytesFromCanonical(normalizeUUIDStr(s))
		if !ok {
			return nil, &ExecError{Code: "22P02",
				Message: fmt.Sprintf("invalid input syntax for type uuid: \"%s\"", s)}
		}
		return append([]byte(nil), raw[:]...), nil
	case "bool", "boolean":
		if d.Kind != KindBool {
			return nil, fmt.Errorf("expected bool, got kind %d", d.Kind)
		}
		if d.BoolValue() {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	case "timestamp", "timestamptz":
		if d.Kind != KindTime {
			return nil, fmt.Errorf("expected time, got kind %d", d.Kind)
		}
		// The ±infinity sentinels ship PG's DT_NOEND / DT_NOBEGIN wire value
		// (PG_INT64_MAX / PG_INT64_MIN micros, timestamp_send) — the heap
		// encode arm in codec.go already does this and the two must agree
		// (Hard-won Rule #2). Without the intercept the KindTime carrier's
		// INT64-extreme nanoseconds fall through TimeValue() and ship a
		// finite ~year-2262 instant. (review/260831-2 EC-7)
		if d.IsTimestampNotFinite() {
			b := make([]byte, 8)
			sentinel := int64(math.MinInt64)
			if d.IsTimestampPosInf() {
				sentinel = math.MaxInt64
			}
			binary.BigEndian.PutUint64(b, uint64(sentinel))
			return b, nil
		}
		return encodeTimestampBinary(d.Int), nil
	case "time", "time without time zone":
		// M0119-0006 (51st slice): before this arm `time` fell through to the
		// default and shipped Datum.Format()'s TEXT under FORMAT binary — a
		// stream no real PG client can read. Upstream time_send
		// (postgres/src/backend/utils/adt/date.c) is exactly the 8-byte
		// big-endian TimeADT, i.e. the same microseconds-since-midnight the heap
		// stores; taking them from pgTimeMicros rather than from Hour/Minute/
		// Second is what carries the hour-24 rule (50th slice) into COPY.
		if d.Kind != KindTime {
			return nil, fmt.Errorf("expected time, got kind %d", d.Kind)
		}
		b := make([]byte, 8)
		binary.BigEndian.PutUint64(b, uint64(pgTimeMicros(d.TimeValue())))
		return b, nil
	case "timetz", "time with time zone":
		// Sibling of the "time" arm. Upstream timetz_send is TimeADT then the
		// int32 zone; the zone's sign convention is PG's (positive = WEST of
		// UTC) while Datum.Scale keeps minutes EAST, so it negates — identical
		// to the heap "timetz" arm in codec.go, which is the twin this must
		// agree with (Hard-won Rule #2).
		if d.Kind != KindTime {
			return nil, fmt.Errorf("expected time, got kind %d", d.Kind)
		}
		b := make([]byte, 12)
		binary.BigEndian.PutUint64(b[:8], uint64(pgTimeMicros(d.TimeValue())))
		binary.BigEndian.PutUint32(b[8:], uint32(int32(-d.TimeTZOffsetSecs())))
		return b, nil
	case "date":
		if d.Kind != KindTime {
			return nil, fmt.Errorf("expected time, got kind %d", d.Kind)
		}
		// Sibling of the timestamp intercept above: DATEVAL_NOEND /
		// DATEVAL_NOBEGIN = PG_INT32_MAX / PG_INT32_MIN days (date_send).
		// (review/260831-2 EC-7)
		if d.IsTimestampNotFinite() {
			b := make([]byte, 4)
			sentinel := int32(math.MinInt32)
			if d.IsTimestampPosInf() {
				sentinel = math.MaxInt32
			}
			binary.BigEndian.PutUint32(b, uint32(sentinel))
			return b, nil
		}
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(pgDaysOfDatum(d)))
		return b, nil
	case "interval":
		// M0119-0006 (55th slice): before this arm an `interval` column fell
		// through to the default, whose KindInterval Datum matches no Kind case
		// and so shipped Datum.Format()'s TEXT ('02:00:00') under FORMAT binary —
		// a stream no real PG client can read. Upstream interval_send
		// (postgres/src/backend/utils/adt/timestamp.c:1022) is
		// pq_sendint64(time) + pq_sendint32(day) + pq_sendint32(month): exactly
		// the {time,day,month} the heap already stores at the same offsets
		// (encodeValuePG's "interval" arm), differing only in byte order, so the
		// two twins share pgIntervalFieldsFromDatum rather than re-deriving the
		// fields. The ±infinity sentinels need no case here either: INTERVAL_NOEND
		// / INTERVAL_NOBEGIN *are* all-fields-at-their-extreme.
		months, days, micros, err := pgIntervalFieldsFromDatum(d)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 16)
		binary.BigEndian.PutUint64(b[:8], uint64(micros))
		binary.BigEndian.PutUint32(b[8:12], uint32(days))
		binary.BigEndian.PutUint32(b[12:16], uint32(months))
		return b, nil
	case "jsonb":
		// M0119-0006 (56th slice): before this arm a `jsonb` column fell through
		// to the default's KindString case and shipped the bare JSON text under
		// FORMAT binary. Upstream jsonb_send
		// (postgres/src/backend/utils/adt/jsonb.c:124) is pq_sendint8(version=1)
		// followed by pq_sendtext of JsonbToCString's output — the LEADING
		// VERSION BYTE is the whole difference, and omitting it makes jsonb_recv
		// read '{' (0x7b = 123) as the version and raise "unsupported jsonb
		// version number 123". Note that the jsonb wire format IS text after that
		// byte: jsonb_send serialises the tree back to a C string rather than
		// shipping the JsonbContainer, which is why goopg — whose heap holds
		// jsonb as varlena text, not as a JEntry tree — can be byte-exact here
		// even though its storage is not (ledgered under M0119-0006).
		// `json` deliberately has NO arm: json_send IS textsend (json.c), i.e.
		// bare text with no version byte, which is exactly what the default arm
		// already emits.
		s, ok := datumAsString(d)
		if !ok {
			return nil, fmt.Errorf("expected string for jsonb, got kind %d", d.Kind)
		}
		// jsonb_send ships JsonbToCString's output — the CANONICAL text — not the
		// input spelling. Canonicalise here so COPY TO agrees with the heap image
		// (encodeValuePG canonicalises via coerceTextLikeDatum) for a value that
		// reached this arm without passing through an input boundary. M0119-0006
		// (64th slice).
		s, err := canonicalizeJSONB(s)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 0, len(s)+1)
		b = append(b, jsonbBinaryVersion)
		return append(b, s...), nil
	case "numeric", "decimal":
		return encodeNumericBinary(d)
	default:
		// text / varchar / char / bytea — raw bytes
		switch d.Kind {
		case KindString:
			// bpcharsend IS textsend (postgres/src/backend/utils/adt/
			// varchar.c), so the bytes look accidentally right — but what
			// textsend ships is the STORED image, which upstream keeps
			// blank-padded to the declared width and goopg keeps trimmed.
			// Measured on PG 18.3: a `char(10)` holding 'ab' is a length-10
			// binary field; goopg wrote 2. catalog.PadBpchar restores it and
			// is a no-op for text/varchar/bytea. M0119-0006 (57th slice).
			return []byte(catalog.PadBpchar(t, d.StringValue())), nil
		case KindBytes:
			return d.BytesValue(), nil
		case KindInt:
			b := make([]byte, 8)
			binary.BigEndian.PutUint64(b, uint64(d.Int))
			return b, nil
		default:
			return []byte(d.Format()), nil
		}
	}
}

// rejectBinaryCopyArray refuses an array column in BINARY COPY, loudly and by
// name, when its element type has no binary form here (array.ElemTypeInfo
// does not know it); arraySendBinary / arrayRecvBinary handle the rest
// (M0149-0050b). Both halves of binary COPY dispatch on the element type name (an array
// column is catalog.Type{Name:<ELEMENT>, IsArray:true}), so before this guard an
// int4[] column reported "expected int, got kind 3" while a text[] or bytea[]
// column fell through to the default raw-bytes arm and SILENTLY shipped the
// array's "{a,b}" text where upstream ships array_send's binary shape (ndim,
// hasnull, elemtype, dims/lbounds, then a 4-byte length + the element's own
// send format per element — postgres/src/backend/utils/adt/arrayfuncs.c
// array_send / array_recv). Emitting the text under BINARY produces a stream no
// real PG client can read, so refusing is the PG-compatible answer until
// array_send/array_recv are ported (deferral ledger, M0119-0006). The TEXT and
// CSV formats are unaffected — they legitimately carry array_out's text.
func rejectBinaryCopyArray(t catalog.Type) error {
	if !t.IsArray {
		return nil
	}
	return &ExecError{Code: "0A000",
		Message: fmt.Sprintf("binary COPY of array type %s[] is not supported", t.Name)}
}

// binaryLengthError is what a fixed-width receive function reports for a
// field of the wrong length: bytes left over after the value is PG's
// CopyReadBinaryAttribute / logicalrep "incorrect binary data format"
// (22P03, the attribute_buf cursor check); too few is pq_getmsgbytes's
// "insufficient data left in message" (08P01).
func binaryLengthError(got, want int) error {
	if got > want {
		return &ExecError{Code: "22P03", Message: "incorrect binary data format"}
	}
	return &ExecError{Code: "08P01", Message: "insufficient data left in message"}
}

func copyBinaryToDatum(t catalog.Type, payload []byte) (Datum, error) {
	if t.IsArray {
		return arrayRecvBinary(t, payload)
	}
	if isHstoreTypeName(t.Name) {
		s, err := hstoreRecv(payload)
		return NewStringDatum(s), err
	}
	switch t.Name {
	case "point", "lseg", "box", "line", "circle", "tid":
		// Twin of the send arm: point_recv … tidrecv, with box_recv's corner
		// reordering and circle_recv / line_recv's rejections. M0149-0001k4.
		s, err := fixedgeo.Recv(t.Name, payload)
		if err != nil {
			var re *fixedgeo.RecvError
			if errors.As(err, &re) {
				return Datum{}, &ExecError{Code: "22P02", Message: re.Msg}
			}
			return Datum{}, err
		}
		return NewStringDatum(s), nil
	case "money":
		// cash_recv: pq_getmsgint64. M0149-0001k4.
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		return moneyDatum(int64(binary.BigEndian.Uint64(payload))), nil
	case "int2", "smallint", "smallserial", "serial2":
		// Decode twin of the "int2" encode arm. Upstream int2recv (int.c:87) is
		// pq_getmsgint(buf, sizeof(int16)); the length is enforced because the
		// binary COPY parser runs pq_getmsgend after each attribute, so a field
		// that is not exactly two bytes is "incorrect binary data format"
		// upstream and an error here. Before this arm the payload came back
		// from the default as a STRING Datum — a smallint column silently held
		// two raw bytes of text (Hard-won Rule #2: encode and decode are twins).
		if len(payload) != 2 {
			return Datum{}, binaryLengthError(len(payload), 2)
		}
		v := int16(binary.BigEndian.Uint16(payload))
		return Datum{Kind: KindInt, Int: int64(v)}, nil
	case "int4", "integer", "int", "serial", "serial4":
		if len(payload) != 4 {
			return Datum{}, binaryLengthError(len(payload), 4)
		}
		v := int32(binary.BigEndian.Uint32(payload))
		return Datum{Kind: KindInt, Int: int64(v)}, nil
	case "int8", "bigint", "bigserial", "serial8":
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		v := int64(binary.BigEndian.Uint64(payload))
		return Datum{Kind: KindInt, Int: v}, nil
	case "float4", "real":
		// Decode twin of the "float4" encode arm: upstream float4recv
		// (float.c:339) is pq_getmsgfloat4, and the binary COPY parser's
		// pq_getmsgend makes any other length "incorrect binary data format".
		// The Datum shape is taken from the heap float4 decode arm
		// (decodePhysicalPGValueMctx, codec.go) — PGFloatOut's shortest round-trip text fed
		// through floatTextDatum — so a value that enters through binary COPY is
		// indistinguishable from the same value entering through INSERT, in
		// Format(), CAST-to-text and every type-agnostic path. Before this arm
		// the default handed back the four raw bytes as a STRING Datum.
		if len(payload) != 4 {
			return Datum{}, binaryLengthError(len(payload), 4)
		}
		f4 := float64(math.Float32frombits(binary.BigEndian.Uint32(payload)))
		return floatTextDatum(PGFloatOut(f4, 32)), nil
	case "float8", "double precision", "double", "float":
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		f8 := math.Float64frombits(binary.BigEndian.Uint64(payload))
		return floatTextDatum(PGFloatOut(f8, 64)), nil
	case "oid", "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation", "regnamespace", "regoper", "regoperator", "regconfig", "regdictionary", "cid":
		// Decode twin of the "oid"/"regproc" encode arm. Upstream oidrecv
		// (oid.c:60) is pq_getmsgint(buf, sizeof(Oid)) and every reg* recv and
		// cidrecv IS oidrecv (regproc.c:198-202 etc.); the binary COPY parser's
		// pq_getmsgend makes any other length "incorrect binary data format".
		// The Datum shape is the heap decode arm's — NewIntDatum over the
		// UNSIGNED 32-bit value, so an identifier that entered through binary
		// COPY compares and indexes identically to the same one entering through
		// INSERT. Before this arm the default handed back the raw bytes as a
		// STRING Datum (Hard-won Rule #2).
		if len(payload) != 4 {
			return Datum{}, binaryLengthError(len(payload), 4)
		}
		return NewIntDatum(int64(binary.BigEndian.Uint32(payload))), nil
	case "xid":
		// xidrecv (xid.c:56) — pq_getmsgint over sizeof(TransactionId).
		if len(payload) != 4 {
			return Datum{}, binaryLengthError(len(payload), 4)
		}
		return NewIntDatum(int64(binary.BigEndian.Uint32(payload))), nil
	case "xid8":
		// xid8recv (xid.c:215) — pq_getmsgint64 over the FullTransactionId.
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		return NewIntDatum(int64(binary.BigEndian.Uint64(payload))), nil
	case "tsvector":
		v, err := tsearch.ReceiveVector(payload)
		if err != nil {
			return Datum{}, tsError(err, 0)
		}
		return NewStringDatum(v.String()), nil
	case "tsquery":
		q, err := tsearch.ReceiveQuery(payload)
		if err != nil {
			return Datum{}, tsError(err, 0)
		}
		return NewStringDatum(q.String()), nil
	case "uuid":
		// uuid_recv (uuid.c:181) copies exactly UUID_LEN bytes. The Datum is the
		// canonical lowercase-with-dashes KindString the heap decode produces —
		// the engine has no uuid Kind and speaks that text everywhere else.
		if len(payload) != 16 {
			return Datum{}, binaryLengthError(len(payload), 16)
		}
		return NewStringDatum(uuidCanonicalFromBytes(payload)), nil
	case "bool", "boolean":
		if len(payload) != 1 {
			return Datum{}, binaryLengthError(len(payload), 1)
		}
		return NewBoolDatum(payload[0] != 0), nil
	case "timestamp", "timestamptz":
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		usec := int64(binary.BigEndian.Uint64(payload))
		// The wire value is the carrier, DT_NOEND / DT_NOBEGIN included
		// (timestamp_recv accepts them unchanged; review/260831-2 EC-7). The
		// column type picks the subtype tag, as the heap decode does, so a value
		// from binary COPY renders like the same value from INSERT in every
		// type-agnostic path. M0119-0006 (41st slice), Hard-won Rule #2.
		if usec != math.MaxInt64 && usec != math.MinInt64 && !validTimestampCarrier(usec) {
			return Datum{}, &ExecError{Code: "22008", Message: "timestamp out of range"}
		}
		return newTimestampDatumFromPGMicros(usec, isTimestampTZTypeName(t.Name)), nil
	case "time", "time without time zone":
		// Decode twin of the "time" arm in datumToCopyBinary. Upstream time_recv
		// range-checks the received TimeADT against [0, USECS_PER_DAY] — the
		// bound is INCLUSIVE, `24:00:00` being a real TimeADT — and raises
		// 22008 outside it, which is what a corrupt or foreign stream deserves
		// instead of a silently out-of-range Datum. (AdjustTimeForTypmod's
		// rounding is NOT applied here: goopg truncates at display, ledgered
		// under M0119-0006.)
		if len(payload) != 8 {
			return Datum{}, binaryLengthError(len(payload), 8)
		}
		micros := int64(binary.BigEndian.Uint64(payload))
		if micros < 0 || micros > usecsPerDay {
			return Datum{}, &ExecError{Code: "22008", Message: "time out of range"}
		}
		return roundTimeDatumToPrecision(NewTimeOfDayDatum(pgTimeFromMicros(micros)), timeColumnPrecision(t)), nil
	case "timetz", "time with time zone":
		// Decode twin of the "timetz" encode arm; upstream timetz_recv reads the
		// TimeADT then the int32 zone and applies the same TZDISP_LIMIT sanity
		// check (±16 h, postgres/src/include/datatype/timestamp.h) with its own
		// 22009 code. Zone sign is flipped back to Datum.Scale's east-of-UTC.
		if len(payload) != 12 {
			return Datum{}, binaryLengthError(len(payload), 12)
		}
		micros := int64(binary.BigEndian.Uint64(payload[:8]))
		if micros < 0 || micros > usecsPerDay {
			return Datum{}, &ExecError{Code: "22008", Message: "time out of range"}
		}
		pgOffset := int32(binary.BigEndian.Uint32(payload[8:12]))
		if pgOffset <= -tzDispLimitSecs || pgOffset >= tzDispLimitSecs {
			return Datum{}, &ExecError{Code: "22009",
				Message: "time zone displacement out of range"}
		}
		return roundTimeDatumToPrecision(NewTimeTZDatum(pgTimeFromMicros(micros), int(-pgOffset)), timeColumnPrecision(t)), nil
	case "date":
		if len(payload) != 4 {
			return Datum{}, binaryLengthError(len(payload), 4)
		}
		days := int32(binary.BigEndian.Uint32(payload))
		// date_recv accepts DATEVAL_NOEND / DATEVAL_NOBEGIN unchanged.
		// (review/260831-2 EC-7)
		d, ok := newDateDatumFromPGDays(days)
		if !ok {
			return Datum{}, &ExecError{Code: "22008", Message: "date out of range"}
		}
		return d, nil
	case "interval":
		// Decode twin of the "interval" encode arm. Upstream interval_recv
		// (timestamp.c:997) is pq_getmsgint64(time) + pq_getmsgint(day) +
		// pq_getmsgint(month), and the binary COPY parser's pq_getmsgend makes
		// any other length "incorrect binary data format". The Datum shape is the
		// heap decode arm's (decodePhysicalPGValueMctx, codec.go) —
		// NewIntervalDatumFull — so an interval that entered through binary COPY
		// sorts, compares and prints identically to the same interval entering
		// through INSERT. Before this arm the default handed the 16 raw bytes back
		// as a STRING Datum, which then made every runtime interval operation
		// lexicographic (Hard-won Rule #2).
		if len(payload) != 16 {
			return Datum{}, binaryLengthError(len(payload), 16)
		}
		micros := int64(binary.BigEndian.Uint64(payload[:8]))
		days := int32(binary.BigEndian.Uint32(payload[8:12]))
		months := int32(binary.BigEndian.Uint32(payload[12:16]))
		// interval_recv's trailing AdjustIntervalForTypmod (timestamp.c:1013):
		// zero the range fields outside the column's declared span and round the
		// sub-second field to the declared SECOND(p) precision at INPUT, instead
		// of storing the received value whole. M0119-0006 (63rd slice).
		return roundIntervalDatumToTypmod(NewIntervalDatumFull(months, days, micros), intervalColumnTypmod(t))
	case "jsonb":
		// Decode twin of the "jsonb" encode arm. Upstream jsonb_recv
		// (jsonb.c:89) reads a 1-byte version, rejects anything but 1 with
		// "unsupported jsonb version number %d", and hands the REMAINING bytes to
		// jsonb_from_cstring — which parses them and raises 22P02 on malformed
		// JSON. Both halves matter: without the version check a stream written by
		// a future jsonb version would be silently stored with its version byte
		// glued to the front of the text, and without the parse a corrupt or
		// foreign stream would put non-JSON into a jsonb column, where every
		// later `->`/`->>` (evalJSONArrow) raises 22P02 at read time instead.
		// Before this arm the default handed the version byte AND the text back
		// as one KindString Datum (Hard-won Rule #2).
		if len(payload) < 1 {
			return Datum{}, fmt.Errorf("jsonb: expected at least 1 byte, got %d", len(payload))
		}
		if payload[0] != jsonbBinaryVersion {
			return Datum{}, &ExecError{Code: "XX000",
				Message: fmt.Sprintf("unsupported jsonb version number %d", payload[0])}
		}
		s := string(payload[1:])
		if !isValidJSONText(s) {
			return Datum{}, &ExecError{Code: "22P02",
				Message: "invalid input syntax for type json"}
		}
		return NewStringDatum(s), nil
	case "numeric", "decimal":
		return decodeNumericBinary(payload)
	case "bytea":
		// bytearecv: the payload IS the value. Before this arm the default
		// handed the raw bytes back as a STRING Datum, which the heap encoder
		// then ran through byteain — so a binary-mode subscription (015_stream.pl
		// with binary = on) failed "invalid input syntax for type bytea" on
		// any value holding a backslash. M0149-0063a.
		return NewBytesDatum(append([]byte(nil), payload...)), nil
	default:
		return NewStringDatum(string(payload)), nil
	}
}

func encodeTimestampBinary(usec int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(usec))
	return b
}

// encodeNumericBinary encodes a Datum (KindNumeric or KindInt) into
// PostgreSQL's binary NUMERIC format:
//
//	int16 ndigits  — number of base-10000 digits
//	int16 weight   — weight of first digit (power of 10000)
//	int16 sign     — 0=positive, 0x4000=negative
//	int16 dscale   — declared decimal precision (digits after point)
//	ndigits × int16 — base-10000 digits, most significant first
func encodeNumericBinary(d Datum) ([]byte, error) {
	var text string
	switch d.Kind {
	case KindNumeric:
		text = d.Format()
	case KindInt:
		text = fmt.Sprintf("%d", d.Int)
	case KindString:
		// numeric_out text, as an array element arrives (arraySendBinary
		// parses array_out's text element by element).
		text = strings.TrimSpace(d.StringValue())
	default:
		return nil, fmt.Errorf("cannot encode kind %d as numeric", d.Kind)
	}

	// Parse the text representation into integer + fractional parts.
	negative := false
	if strings.HasPrefix(text, "-") {
		negative = true
		text = text[1:]
	}
	dotIdx := strings.IndexByte(text, '.')
	var intPart, fracPart string
	var dscale int16
	if dotIdx >= 0 {
		intPart = text[:dotIdx]
		fracPart = text[dotIdx+1:]
		dscale = int16(len(fracPart))
	} else {
		intPart = text
	}

	// Pad fracPart to a multiple of 4.
	for len(fracPart)%4 != 0 {
		fracPart += "0"
	}

	// Convert intPart to base-10000 groups (from right to left).
	// pad to multiple of 4
	for len(intPart)%4 != 0 {
		intPart = "0" + intPart
	}
	var intGroups []uint16
	for i := 0; i < len(intPart); i += 4 {
		v := 0
		for _, c := range intPart[i : i+4] {
			v = v*10 + int(c-'0')
		}
		intGroups = append(intGroups, uint16(v))
	}

	// Convert fracPart to base-10000 groups (left to right).
	var fracGroups []uint16
	for i := 0; i < len(fracPart); i += 4 {
		v := 0
		for _, c := range fracPart[i : i+4] {
			v = v*10 + int(c-'0')
		}
		fracGroups = append(fracGroups, uint16(v))
	}

	// Trim leading zero groups from intGroups and trailing zero groups from fracGroups.
	for len(intGroups) > 0 && intGroups[0] == 0 {
		intGroups = intGroups[1:]
	}
	for len(fracGroups) > 0 && fracGroups[len(fracGroups)-1] == 0 {
		fracGroups = fracGroups[:len(fracGroups)-1]
	}

	digits := append(intGroups, fracGroups...)
	ndigits := int16(len(digits))
	weight := int16(len(intGroups)) - 1

	var sign int16
	if negative {
		sign = 0x4000
	}

	buf := make([]byte, 8+int(ndigits)*2)
	binary.BigEndian.PutUint16(buf[0:], uint16(ndigits))
	binary.BigEndian.PutUint16(buf[2:], uint16(weight))
	binary.BigEndian.PutUint16(buf[4:], uint16(sign))
	binary.BigEndian.PutUint16(buf[6:], uint16(dscale))
	for i, d := range digits {
		binary.BigEndian.PutUint16(buf[8+i*2:], d)
	}
	return buf, nil
}

func decodeNumericBinary(payload []byte) (Datum, error) {
	if len(payload) < 8 {
		return Datum{}, fmt.Errorf("numeric: payload too short (%d bytes)", len(payload))
	}
	ndigits := int(binary.BigEndian.Uint16(payload[0:]))
	weight := int(int16(binary.BigEndian.Uint16(payload[2:])))
	sign := binary.BigEndian.Uint16(payload[4:])
	dscale := int(binary.BigEndian.Uint16(payload[6:]))

	if len(payload) < 8+ndigits*2 {
		return Datum{}, fmt.Errorf("numeric: payload has %d bytes, need %d", len(payload), 8+ndigits*2)
	}

	digits := make([]int64, ndigits)
	for i := range digits {
		digits[i] = int64(binary.BigEndian.Uint16(payload[8+i*2:]))
	}

	// review/260831 EC-16: an int64 mantissa used to be accumulated here digit
	// by digit, purely to decide between a "small numeric" fast path and the
	// big.Int path — and BOTH arms called decodeNumericBinaryViaBig, because
	// the fast path was never finished (its own comment said "we need to add
	// fractional"). Every binary NUMERIC in a COPY paid that loop for nothing.
	return decodeNumericBinaryViaBig(digits, weight, sign, dscale)
}

func decodeNumericBinaryViaBig(digits []int64, weight int, sign uint16, dscale int) (Datum, error) {
	if len(digits) == 0 {
		return newNumeric(big.NewInt(0), 0), nil
	}
	// Build the value = sum(digits[i] * 10000^(weight-i))
	val := new(big.Int)
	ten000 := big.NewInt(10000)
	for i, d := range digits {
		exp := weight - i
		coeff := new(big.Int).SetInt64(d)
		if exp > 0 {
			pow := new(big.Int).Exp(ten000, big.NewInt(int64(exp)), nil)
			coeff.Mul(coeff, pow)
		} else if exp < 0 {
			// Divide by 10000^|exp| — handled by dscale tracking
			_ = exp
		}
		val.Add(val, coeff)
	}
	// Multiply by 10^dscale to get integer mantissa at the right scale.
	scale := big.NewInt(1)
	for i := 0; i < dscale; i++ {
		scale.Mul(scale, big.NewInt(10))
	}
	// Add fractional digits: digits after weight 0 contribute.
	// Actually rebuild via string text for correctness.
	text := numericBinaryToString(digits, weight, dscale)
	if sign == 0x4000 {
		text = "-" + text
	}
	m, s, err := parseNumeric(text)
	if err != nil {
		return Datum{}, fmt.Errorf("numeric decode: %w", err)
	}
	_ = val
	_ = scale
	return newNumeric(m, int(s)), nil
}

func numericBinaryToString(digits []int64, weight int, dscale int) string {
	// Convert base-10000 digits + weight to a decimal string.
	// weight=0 means digits[0] is the ones place (in base 10000).
	var intDigits []string
	var fracDigits []string

	for i, d := range digits {
		s := fmt.Sprintf("%04d", d)
		exp := weight - i
		if exp >= 0 {
			intDigits = append(intDigits, s)
		} else {
			fracDigits = append(fracDigits, s)
		}
	}

	intStr := strings.Join(intDigits, "")
	if intStr == "" {
		intStr = "0"
	}
	// Trim leading zeros but keep at least one digit.
	for len(intStr) > 1 && intStr[0] == '0' {
		intStr = intStr[1:]
	}

	if dscale == 0 {
		return intStr
	}

	fracStr := strings.Join(fracDigits, "")
	// Pad/trim fracStr to exactly dscale digits.
	for len(fracStr) < dscale {
		fracStr += "0"
	}
	if len(fracStr) > dscale {
		fracStr = fracStr[:dscale]
	}
	return intStr + "." + fracStr
}

func appendInt16(dst []byte, v int16) []byte {
	return append(dst, byte(v>>8), byte(v))
}

func appendInt32(dst []byte, v int32) []byte {
	return append(dst, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}
