package libpq

import (
	"context"
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Frame is one PostgreSQL post-startup message: a 1-byte type tag and a
// payload (which excludes the 4-byte length header in the wire form).
//
// The Payload slice is borrowed from the FrameReader's internal buffer and
// is only valid until the next ReadFrame call. Callers that need the bytes
// to outlive the next read must copy.
type Frame struct {
	Type    byte
	Payload []byte
}

// FrameReader reads length-prefixed PostgreSQL messages from an io.Reader.
//
// Use ReadStartupPacket exactly once at the start of a connection (the
// startup packet has no leading type byte). Use ReadFrame for every
// subsequent message.
type FrameReader struct {
	r        *bufio.Reader
	buf      []byte // grows on demand, capped by MaxRegularMessageLength
	maxStart int
	maxRegul int

	// OnBeforeRead / OnAfterRead are optional hooks called before and
	// after every ReadFrame / ReadStartupPacket. The server sets these
	// from serveConn so the activity package can record ClientRead
	// wait events (Stage B wait-event taxonomy).
	OnBeforeRead func()
	OnAfterRead  func()

	// PayloadBuffer, when non-nil, supplies the memory for every ReadFrame
	// payload instead of the reused internal buffer, so the caller may retain
	// payloads. It receives the message type and the length word as sent (which
	// counts itself), must return length-4 bytes, and takes over all length
	// checks: the reader's own limit does not apply. An error it returns ends
	// ReadFrame, with the payload unread.
	PayloadBuffer func(typ byte, length uint32) ([]byte, error)
}

// NewFrameReader wraps r with the production message-size limits.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{
		r:        bufio.NewReader(r),
		maxStart: MaxStartupPacketLength,
		maxRegul: MaxRegularMessageLength,
	}
}

// Reader gives what follows the last frame, for a caller that reads the rest itself.
func (fr *FrameReader) Reader() io.Reader { return fr.r }

// NewFrameReaderWithLimit wraps r with a custom regular-message payload limit.
// Use in tests to exercise the overflow path without sending multi-MiB messages.
func NewFrameReaderWithLimit(r io.Reader, maxPayload int) *FrameReader {
	return &FrameReader{
		r:        bufio.NewReader(r),
		maxStart: MaxStartupPacketLength,
		maxRegul: maxPayload,
	}
}

// ReadStartupPacket reads the very first message on a connection. It returns
// the 4-byte version-or-special-code value and the remaining payload (all
// bytes after the 4-byte version, NUL-terminated key/value list for a
// regular startup, or special-code-specific bytes otherwise).
//
// On EOF before any byte has been read, it returns (0, nil, io.EOF) so the
// caller can distinguish "client closed without sending anything" (a common
// no-op probe) from "client sent a partial packet".
func (fr *FrameReader) ReadStartupPacket() (version uint32, payload []byte, err error) {
	if fr.OnBeforeRead != nil {
		fr.OnBeforeRead()
	}
	defer func() {
		if fr.OnAfterRead != nil {
			fr.OnAfterRead()
		}
	}()
	var lenBuf [4]byte
	n, err := io.ReadFull(fr.r, lenBuf[:1])
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return 0, nil, io.EOF
		}
		return 0, nil, fmt.Errorf("read startup length byte: %w", err)
	}
	if n == 0 {
		return 0, nil, io.EOF
	}
	if _, err := io.ReadFull(fr.r, lenBuf[1:]); err != nil {
		return 0, nil, fmt.Errorf("incomplete startup length: %w", err)
	}
	total := binary.BigEndian.Uint32(lenBuf[:])
	if total < 8 || int(total) > fr.maxStart {
		return 0, nil, fmt.Errorf("invalid startup packet length %d", total)
	}
	body := make([]byte, int(total)-4)
	if _, err := io.ReadFull(fr.r, body); err != nil {
		return 0, nil, fmt.Errorf("incomplete startup packet body: %w", err)
	}
	version = binary.BigEndian.Uint32(body[:4])
	return version, body[4:], nil
}

// ReadFrame reads one post-startup message. The returned Frame.Payload aliases
// an internal buffer reused on the next call; copy if you need to retain it.
func (fr *FrameReader) ReadFrame() (Frame, error) {
	if fr.OnBeforeRead != nil {
		fr.OnBeforeRead()
	}
	defer func() {
		if fr.OnAfterRead != nil {
			fr.OnAfterRead()
		}
	}()
	var hdr [5]byte
	if _, err := io.ReadFull(fr.r, hdr[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			return Frame{}, io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	total := binary.BigEndian.Uint32(hdr[1:5])
	if fr.PayloadBuffer != nil {
		buf, err := fr.PayloadBuffer(hdr[0], total)
		if err != nil {
			return Frame{Type: hdr[0]}, err
		}
		if _, err := io.ReadFull(fr.r, buf); err != nil {
			return Frame{}, fmt.Errorf("frame %q: %w", hdr[0], err)
		}
		return Frame{Type: hdr[0], Payload: buf}, nil
	}
	if total < 4 {
		return Frame{}, fmt.Errorf("frame %q: length %d below minimum", hdr[0], total)
	}
	payloadLen := int(total) - 4
	if payloadLen > fr.maxRegul {
		// Drain the oversized payload so the connection stream stays
		// synchronised — allows the caller to send a proper error response
		// and continue instead of dropping the connection silently.
		if _, drainErr := io.CopyN(io.Discard, fr.r, int64(payloadLen)); drainErr != nil {
			return Frame{}, fmt.Errorf("frame %q: payload %d exceeds limit %d, drain failed: %w", hdr[0], payloadLen, fr.maxRegul, drainErr)
		}
		return Frame{}, fmt.Errorf("%w: frame %q payload %d bytes", ErrFrameTooLarge, hdr[0], payloadLen)
	}
	if cap(fr.buf) < payloadLen {
		fr.buf = make([]byte, payloadLen)
	} else {
		fr.buf = fr.buf[:payloadLen]
	}
	if payloadLen > 0 {
		if _, err := io.ReadFull(fr.r, fr.buf); err != nil {
			return Frame{}, fmt.Errorf("frame %q: %w", hdr[0], err)
		}
	}
	return Frame{Type: hdr[0], Payload: fr.buf}, nil
}

// FrameWriter emits PostgreSQL backend messages to an io.Writer.
//
// FrameWriter buffers writes; call Flush to commit them. Concurrent use is
// not supported — pair one FrameWriter with one connection-handler goroutine.
type FrameWriter struct {
	w   *bufio.Writer
	hdr [5]byte

	// OnBeforeWrite / OnAfterWrite are optional hooks called before and
	// after every write to the socket, not for each message. The server sets these
	// from serveConn so the activity package can record ClientWrite
	// wait events (Stage B wait-event taxonomy).
	OnBeforeWrite func()
	OnAfterWrite  func()

	// Statement is the string of the simple Query message, for the position
	// of an error.
	Statement string

	// Terminated, when non-nil, reports that the session is to end, after it has
	// told the client why.
	Terminated func() bool

	// Ending, when non-nil, reports that the session is to end, and tells the
	// client nothing.
	Ending func() bool

	// QueryContext, when non-nil, gives the statement a new context after
	// ErrClientGone, which a cancel or the end of the session ends.
	QueryContext func() context.Context

	// OnMute runs before Mute drops the output.
	OnMute func()

	// TxStatusFn, when non-nil, supplies the 1-byte transaction status that
	// ReadyForQuery / ReadyForQueryAfterError put in the 'Z' message: 'I'
	// (idle), 'T' (in a transaction block) or 'E' (in a FAILED transaction
	// block). The server installs it from serveConn so the byte tracks the
	// connection's connTxState. afterError is true when the 'Z' terminates an
	// ErrorResponse — see ReadyForQueryAfterError.
	//
	// Clients act on this byte: libpq exposes it as PQtransactionStatus, and
	// pgbench uses it to decide whether a failed transaction still needs a
	// ROLLBACK. A connection that always answered 'I' made pgbench skip that
	// ROLLBACK and then hit 25P02 on the next BEGIN (AI-20260810-011258-006).
	TxStatusFn func(afterError bool) TransactionStatus

	// ClientMinMessagesFn, when non-nil, supplies the connection's current
	// client_min_messages GUC value. WriteNoticeResponse consults it to
	// decide whether a NOTICE/WARNING is visible to this client, mirroring
	// should_output_to_client in postgres/src/backend/utils/error/elog.c.
	// The server installs it from runPostStartupLoop, which is also why a
	// nil hook means "send everything": messages emitted before the startup
	// handshake completes are unfiltered, matching upstream's
	// ClientAuthInProgress carve-out (client_min_messages is honored only
	// after authentication).
	ClientMinMessagesFn func() string

	// OnErrorSent, when non-nil, runs after every ErrorResponse, before any
	// later message. The server aborts the current transaction there, as
	// PostgresMain does after EmitErrorReport, so that warnings the abort
	// raises arrive between the ErrorResponse and ReadyForQuery.
	OnErrorSent func()

	// holdTag makes WriteCommandComplete keep the tag in heldTag instead of
	// sending it (HoldCommandComplete).
	holdTag bool
	hasTag  bool
	heldTag string

	// M0092-0004: per-connection scratch buffers for WriteDataRowReuse.
	// Reused across rows AND across statements on the same connection
	// (pgbench-style workloads issue many single-row SELECTs in a row).
	// payloadBuf backs the wire-frame payload; valueBuf holds the
	// concatenated column wire-text bytes; cells indexes into valueBuf.
	dataRowPayload []byte
	dataRowValues  []byte
	dataRowCells   [][]byte
}

// DataRowScratch hands the caller the FrameWriter's per-connection
// scratch buffers for building a DataRow without per-row allocations.
// Caller must use the returned slices, write the row via
// PutDataRowScratch, and never retain references past the next
// PutDataRowScratch call. (M0092-0004.)
func (fw *FrameWriter) DataRowScratch(ncols int) (cells [][]byte, valueBuf []byte) {
	cells = fw.dataRowCells[:0]
	if cap(cells) < ncols {
		cells = make([][]byte, 0, ncols)
	}
	return cells, fw.dataRowValues[:0]
}

// PutDataRowScratch writes a DataRow built from the scratch returned
// by DataRowScratch and stashes the (possibly grown) buffers back on
// the FrameWriter for reuse. (M0092-0004.)
func (fw *FrameWriter) PutDataRowScratch(cells [][]byte, valueBuf []byte) error {
	payload, err := fw.WriteDataRowReuse(cells, fw.dataRowPayload)
	fw.dataRowPayload = payload
	fw.dataRowValues = valueBuf
	fw.dataRowCells = cells
	return err
}

// NewFrameWriter wraps w with a buffered writer sized for typical message
// volumes during startup (tens of small messages back-to-back).
func NewFrameWriter(w io.Writer) *FrameWriter {
	fw := &FrameWriter{}
	fw.w = bufio.NewWriterSize(&hookedWriter{fw, w}, sendBufferSize)
	return fw
}

// sendBufferSize is larger than PQ_SEND_BUFFER_SIZE (8 kB): a write costs a
// goroutine more than it costs a process.
const sendBufferSize = 32 << 10

// hookedWriter calls the hooks of fw around the writes to w.
type hookedWriter struct {
	fw *FrameWriter
	w  io.Writer
}

func (h *hookedWriter) Write(b []byte) (int, error) {
	if h.fw.OnBeforeWrite != nil {
		h.fw.OnBeforeWrite()
	}
	n, err := h.w.Write(b)
	if h.fw.OnAfterWrite != nil {
		h.fw.OnAfterWrite()
	}
	return n, err
}

// WriteFrame emits a complete message: type byte, 4-byte big-endian length
// (payload length + 4), then payload. Returns the first error encountered;
// callers typically Flush() once after a logical batch (e.g. the full
// startup reply).
func (fw *FrameWriter) WriteFrame(typ byte, payload []byte) error {
	if len(payload) > MaxRegularMessageLength {
		return fmt.Errorf("WriteFrame %q: payload %d exceeds %d", typ, len(payload), MaxRegularMessageLength)
	}
	fw.hdr[0] = typ
	binary.BigEndian.PutUint32(fw.hdr[1:5], uint32(len(payload)+4))
	if _, err := fw.w.Write(fw.hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := fw.w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// WriteRaw emits raw bytes (no framing) — used for SSLRequest/GSSENCRequest
// single-byte responses ('N' / 'S'), where the byte is sent before any
// framed messages exist.
func (fw *FrameWriter) WriteRaw(b []byte) error {
	_, err := fw.w.Write(b)
	return err
}

// ErrClientGone is the cause of a statement's cancel when the client closed the
// connection.
var ErrClientGone = errors.New("client connection lost")

// WithoutClient is the context to go on with after ErrClientGone.
func (fw *FrameWriter) WithoutClient() context.Context {
	if fw.QueryContext == nil {
		return context.Background()
	}
	return fw.QueryContext()
}

// SessionEnding reports that the session is being terminated.
func (fw *FrameWriter) SessionEnding() bool { return fw.Ending != nil && fw.Ending() }

// Mute sends what is buffered and drops everything written later
// (whereToSendOutput = DestNone).
func (fw *FrameWriter) Mute() {
	_ = fw.w.Flush()
	if fw.OnMute != nil {
		fw.OnMute()
	}
	fw.w.Reset(io.Discard)
}

// Flush flushes the underlying buffered writer.
func (fw *FrameWriter) Flush() error {
	return fw.w.Flush()
}

// ParseStartupParameters parses the NUL-terminated key/value pairs that
// follow the 4-byte version of a regular startup packet. It returns a map
// of parameters in insertion order using a slice (preserving order matters
// for round-tripping `application_name` and similar). Duplicate keys keep
// the first value (matches upstream behaviour).
//
// The buffer is expected to be the slice returned by ReadStartupPacket
// (i.e. without the 4-byte version prefix). It must end in a NUL byte
// terminating the final empty key.
func ParseStartupParameters(buf []byte) (map[string]string, error) {
	params := map[string]string{}
	if len(buf) == 0 {
		return nil, errors.New("startup parameters: empty buffer")
	}
	i := 0
	for i < len(buf) {
		key, n, err := readCString(buf[i:])
		if err != nil {
			return nil, fmt.Errorf("startup parameter key: %w", err)
		}
		i += n
		if key == "" {
			return params, nil
		}
		if i >= len(buf) {
			return nil, errors.New("startup parameters: missing value")
		}
		val, n, err := readCString(buf[i:])
		if err != nil {
			return nil, fmt.Errorf("startup parameter value for %q: %w", key, err)
		}
		i += n
		if _, exists := params[key]; !exists {
			params[key] = val
		}
	}
	return nil, errors.New("startup parameters: missing terminating empty key")
}

// readCString parses one NUL-terminated string and returns the string, the
// number of bytes consumed (including the NUL), and an error if no NUL was
// found.
func readCString(buf []byte) (string, int, error) {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), i + 1, nil
		}
	}
	return "", 0, errors.New("unterminated C string")
}
