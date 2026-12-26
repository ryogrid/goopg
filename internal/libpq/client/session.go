package client

import (
	"context"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/goopg/goopg/internal/libpq"
)

// Status is ConnStatusType after connecting.
type Status int

const (
	StatusOK  Status = iota // CONNECTION_OK
	StatusBad               // CONNECTION_BAD
)

// TxStatus is PGTransactionStatusType.
type TxStatus int

const (
	TxIdle    TxStatus = iota // PQTRANS_IDLE
	TxActive                  // PQTRANS_ACTIVE
	TxInTrans                 // PQTRANS_INTRANS
	TxInError                 // PQTRANS_INERROR
	TxUnknown                 // PQTRANS_UNKNOWN
)

// maxQueryParams is PQ_QUERY_PARAM_MAX_LIMIT.
const maxQueryParams = 65535

type asyncStatus int

const (
	asyncIdle asyncStatus = iota
	asyncBusy
	asyncReady // a result is waiting in Conn.result
	asyncCopyIn
	asyncCopyOut
	asyncCopyBoth
)

type queryClass int

const (
	queryNone queryClass = iota
	querySimple
	queryExtended
	queryPrepare
)

type triBool int8

const (
	triUnknown triBool = iota
	triYes
	triNo
)

func triOf(b bool) triBool {
	if b {
		return triYes
	}
	return triNo
}

// Conn is a connection to a PostgreSQL server (PGconn).
type Conn struct {
	cfg *config

	status Status
	async  asyncStatus
	xact   TxStatus
	msg    errBuf

	attempt // the state of the current physical connection

	inbox    *inbox
	batch    []message // taken from inbox, not yet interpreted from batch[next] on
	next     int
	spare    []message
	lastRows int   // of the latest result
	readErr  error // the stream ended, seen once batch is used up

	// The command in progress (cmd_queue_head).
	class queryClass
	ahead []aheadCommand // sent by SendQueryAhead, not begun yet
	query string

	// The result under construction. errorResult means that a client-side error
	// is pending whose text is in msg.
	result      *Result
	errorResult bool

	writeFailed bool
	writeErrMsg string

	notice func(*Fields)

	// open is false once the socket is gone; Cancel and PeerClosed read it from
	// other goroutines.
	open atomic.Bool
}

// String identifies the connection without its secrets.
func (c *Conn) String() string {
	return "client.Conn{pid " + strconv.Itoa(c.pid) + "}"
}

// GoString is String for the %#v verb.
func (c *Conn) GoString() string { return c.String() }

// Status is PQstatus. A connection the server has closed stays StatusOK until
// an operation notices it.
func (c *Conn) Status() Status { return c.status }

// TransactionStatus is PQtransactionStatus.
func (c *Conn) TransactionStatus() TxStatus {
	switch {
	case c.status != StatusOK:
		return TxUnknown
	case c.async != asyncIdle || len(c.ahead) > 0:
		return TxActive
	}
	return c.xact
}

// ServerVersion is PQserverVersion, e.g. 180003; 0 if the connection is bad.
func (c *Conn) ServerVersion() int {
	if c.status != StatusOK {
		return 0
	}
	return c.serverVersion
}

// BackendPID is PQbackendPID; 0 if the connection is bad.
func (c *Conn) BackendPID() int {
	if c.status != StatusOK {
		return 0
	}
	return c.pid
}

// UsedPassword is PQconnectionUsedPassword: the server asked for a password.
func (c *Conn) UsedPassword() bool { return c.passwordNeeded }

// ParameterStatus is PQparameterStatus; "" for a parameter not reported.
func (c *Conn) ParameterStatus(name string) string { return c.params[name] }

// SSLInUse is PQsslInUse.
func (c *Conn) SSLInUse() bool { return c.tls != nil }

// ErrorMessage is PQerrorMessage without the trailing newline: everything that
// went wrong since the last command was started.
func (c *Conn) ErrorMessage() string { return chomp(c.msg.text) }

// SetNoticeHandler installs the receiver of server notices. It runs on the
// goroutine that uses the connection, inside IsBusy, GetResult and the like.
// Without a handler notices are discarded, as are those sent while connecting.
func (c *Conn) SetNoticeHandler(h func(*Fields)) { c.notice = h }

func (c *Conn) internalNotice(text string) {
	if c.notice == nil {
		return
	}
	f := &Fields{}
	f.add(DiagMessagePrimary, text)
	f.add(DiagSeverity, "NOTICE")
	f.add(DiagSeverityNonLocalized, "NOTICE")
	c.notice(f)
}

// ---- input ----

var alwaysReady = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// Ready returns a channel that is closed while input is waiting, the
// counterpart of a readable PQsocket. Get a new one for every wait:
//
//	for c.IsBusy() {
//		select {
//		case <-c.Ready():
//		case <-ctx.Done(): ...
//		}
//		if err := c.ConsumeInput(); err != nil { ... }
//	}
//
// Input is not necessarily a complete result. It is also ready when the server
// has closed the connection.
func (c *Conn) Ready() <-chan struct{} {
	if c.inbox == nil || c.next < len(c.batch) || c.readErr != nil {
		return alwaysReady
	}
	return c.inbox.ready()
}

// ConsumeInput is PQconsumeInput: it takes over whatever input has arrived, and
// fails if there is none left and the connection is broken.
func (c *Conn) ConsumeInput() error {
	if !c.readData() {
		return c.msg.err()
	}
	return nil
}

// readData is pqReadData; it returns false when the connection is lost.
func (c *Conn) readData() bool {
	if c.status == StatusBad && !c.open.Load() {
		c.msg.appendf("connection not open")
		return false
	}
	if c.next < len(c.batch) {
		return true
	}
	if c.readErr == nil {
		var taken []message
		taken, c.readErr = c.inbox.take(c.spare)
		if taken != nil {
			c.spare = c.batch
			if cap(c.spare) > 4096 {
				c.spare = nil // do not keep the queue of a huge result
			}
			c.batch, c.next = taken, 0
		}
	}
	if c.readErr == nil {
		return true
	}
	if _, isSync := c.readErr.(*syncLossError); isSync {
		return true // for parseInput to report
	}
	c.msg.appendRaw(c.readFailure(c.readErr))
	c.dropConnection()
	c.status = StatusBad
	return false
}

// parseInput is pqParseInput3: it interprets queued messages until a result is
// complete or the queue is empty.
func (c *Conn) parseInput() {
	for {
		if c.async == asyncIdle && len(c.ahead) > 0 {
			return // what follows answers the next command
		}
		if c.next >= len(c.batch) {
			if lost, ok := c.readErr.(*syncLossError); ok && c.status == StatusOK {
				c.syncLoss(lost)
			}
			return
		}
		m := c.batch[c.next]
		if c.async != asyncBusy && c.async != asyncIdle &&
			m.typ != libpq.MsgNoticeResponse && m.typ != libpq.MsgNotificationResponse {
			return
		}
		r := payloadReader{buf: m.payload}
		if !c.handleMessage(m.typ, &r) {
			return // the message starts the next result
		}
		if c.status == StatusBad {
			return
		}
		c.batch[c.next] = message{}
		c.next++
		if r.bad || len(r.buf) != 0 {
			c.msg.appendf("message contents do not agree with length in message type \"%c\"", m.typ)
			c.saveErrorResult()
			c.async = asyncReady
		}
	}
}

func (c *Conn) syncLoss(e *syncLossError) {
	c.msg.appendf("lost synchronization with server: got message type \"%c\", length %d", e.typ, e.length)
	c.fatal()
}

// fatal is handleFatalError.
func (c *Conn) fatal() {
	c.saveErrorResult()
	c.async = asyncReady
	c.dropConnection()
	c.status = StatusBad
}

// handleMessage interprets one message. It returns false, without having used
// it up, if the message has to wait until the current result is collected.
func (c *Conn) handleMessage(typ byte, r *payloadReader) bool {
	switch typ {
	case libpq.MsgNotificationResponse:
		r.uint32() // LISTEN is never issued here, so nothing collects these
		r.cstring()
		r.cstring()
		return true
	case libpq.MsgNoticeResponse:
		c.errorOrNotice(r, false)
		return true
	}

	if c.async == asyncIdle {
		switch typ {
		case libpq.MsgErrorResponse:
			c.errorOrNotice(r, false)
		case libpq.MsgParameterStatus:
			c.parameterStatus(r)
		default:
			c.internalNotice("message type 0x" + hexByte(typ) + " arrived from server while idle")
			r.skip()
		}
		return true
	}

	switch typ {
	case libpq.MsgCommandComplete:
		tag := r.cstring()
		if !c.pending() {
			c.result = &Result{Status: CommandOK}
		}
		if c.result != nil {
			c.result.Tag = tag
		}
		c.async = asyncReady
	case libpq.MsgErrorResponse:
		c.errorOrNotice(r, true)
		c.async = asyncReady
	case libpq.MsgReadyForQuery:
		switch r.byte() {
		case 'I':
			c.xact = TxIdle
		case 'T':
			c.xact = TxInTrans
		case 'E':
			c.xact = TxInError
		default:
			c.xact = TxUnknown
		}
		c.class, c.query = queryNone, ""
		c.async = asyncIdle
	case libpq.MsgEmptyQueryResponse:
		if !c.pending() {
			c.result = &Result{Status: EmptyQuery}
		}
		c.async = asyncReady
	case libpq.MsgParseComplete:
		if c.class == queryPrepare {
			if !c.pending() {
				c.result = &Result{Status: CommandOK}
			}
			c.async = asyncReady
		}
	case libpq.MsgBindComplete, libpq.MsgCloseComplete, libpq.MsgNoData, libpq.MsgCopyDone:
	case libpq.MsgParameterStatus:
		c.parameterStatus(r)
	case libpq.MsgBackendKeyData:
		c.backendKeyData(r)
	case libpq.MsgRowDescription:
		switch {
		case c.errorResult || c.result != nil && c.result.Status == FatalError:
			r.skip()
		case c.result == nil:
			c.rowDescription(r)
		default:
			c.async = asyncReady
			return false
		}
	case libpq.MsgParameterDesc:
		r.skip() // only sent in answer to a statement Describe, which is not used
	case libpq.MsgDataRow:
		switch {
		case c.result != nil && c.result.Status == TuplesOK:
			c.dataRow(r)
		case c.errorResult || c.result != nil && c.result.Status == FatalError:
			r.skip()
		default:
			c.msg.appendf("server sent data (\"D\" message) without prior row description (\"T\" message)")
			c.saveErrorResult()
			r.skip()
		}
	case libpq.MsgCopyInResponse:
		c.copyStart(r, CopyIn, asyncCopyIn)
	case libpq.MsgCopyOutResponse:
		c.copyStart(r, CopyOut, asyncCopyOut)
	case libpq.MsgCopyBothResponse:
		c.copyStart(r, CopyBoth, asyncCopyBoth)
	case libpq.MsgCopyData:
		r.skip()
	default:
		c.msg.appendf("unexpected response from server; first received character was \"%c\"", typ)
		c.saveErrorResult()
		c.async = asyncReady
		r.skip()
	}
	return true
}

// pending is pgHavePendingResult.
func (c *Conn) pending() bool { return c.result != nil || c.errorResult }

// saveErrorResult is pqSaveErrorResult.
func (c *Conn) saveErrorResult() {
	c.result = nil
	c.errorResult = true
}

func (c *Conn) clearResult() {
	c.result = nil
	c.errorResult = false
}

// messageError reports a malformed message as the result of the command.
func (c *Conn) messageError(text string, r *payloadReader) {
	c.msg.appendf("%s", text)
	c.saveErrorResult()
	r.skip()
}

func (c *Conn) rowDescription(r *payloadReader) {
	n := int(r.uint16())
	res := &Result{Status: TuplesOK}
	if !r.bad {
		res.Columns = make([]Column, n)
	}
	for i := range res.Columns {
		res.Columns[i] = Column{
			Name:     r.cstring(),
			TableOID: r.uint32(),
			AttNum:   int16(r.uint16()),
			TypeOID:  r.uint32(),
			TypeLen:  int16(r.uint16()),
			TypeMod:  int32(r.uint32()),
			Format:   int16(r.uint16()),
		}
	}
	if r.bad {
		c.messageError("insufficient data in \"T\" message", r)
		return
	}
	c.result = res
}

func (c *Conn) dataRow(r *payloadReader) {
	res := c.result
	n := int(r.uint16())
	switch {
	case r.bad:
		c.messageError("insufficient data in \"D\" message", r)
		return
	case n != len(res.Columns):
		c.messageError("unexpected field count in \"D\" message", r)
		return
	}
	row := r.buf
	p := row
	for range n {
		if len(p) < 4 {
			r.bad = true
		} else if length := int32(binary.BigEndian.Uint32(p)); length < 0 {
			p = p[4:]
		} else if int(length) > len(p)-4 {
			r.bad = true
		} else {
			p = p[4+length:]
		}
		if r.bad {
			c.messageError("insufficient data in \"D\" message", r)
			return
		}
	}
	r.buf = p
	if res.rows == nil { // the next FETCH of a cursor brings as many rows as the last one
		res.rows = make([][]byte, 0, min(c.lastRows, 10000))
	}
	res.rows = append(res.rows, row)
	c.lastRows = len(res.rows)
}

func (c *Conn) copyStart(r *payloadReader, status ResultStatus, async asyncStatus) {
	res := &Result{Status: status}
	r.byte()
	n := int(r.uint16())
	for i := 0; i < n && !r.bad; i++ {
		res.Columns = append(res.Columns, Column{Format: int16(r.uint16())})
	}
	c.result = res
	c.async = async
}

func (c *Conn) errorOrNotice(r *payloadReader, isError bool) {
	f := &Fields{}
	for {
		code := r.byte()
		if r.bad || code == 0 {
			break
		}
		f.add(code, r.cstring())
	}
	if r.bad {
		return // parseInput reports the bad length
	}
	if state, ok := f.Lookup(DiagSQLState); ok {
		c.lastSQLState = state
	}
	if !isError {
		if c.notice != nil {
			c.notice(f)
		}
		return
	}
	text := buildErrorMessage(f, true, c.query, c.params["client_encoding"] == "UTF8")
	c.errorResult = false
	c.result = &Result{Status: FatalError, Err: f, ErrMsg: text}
	c.msg.appendRaw(text)
}

func (c *Conn) parameterStatus(r *payloadReader) {
	name, value := r.cstring(), r.cstring()
	if r.bad {
		return
	}
	c.params[name] = value
	switch name {
	case "server_version":
		c.serverVersion = parseServerVersion(value)
	case "default_transaction_read_only":
		c.defaultReadOnly = triOf(value == "on")
	case "in_hot_standby":
		c.inHotStandby = triOf(value == "on")
	}
}

// parseServerVersion turns server_version into PQserverVersion's number.
func parseServerVersion(s string) int {
	var v [3]int
	n := 0
	for n < 3 {
		digits := len(s) - len(strings.TrimLeft(s, "0123456789"))
		if digits == 0 {
			break
		}
		v[n], _ = strconv.Atoi(s[:digits])
		n++
		if s = s[digits:]; !strings.HasPrefix(s, ".") {
			break
		}
		s = s[1:]
	}
	switch {
	case n == 3:
		return (100*v[0]+v[1])*100 + v[2]
	case n == 2 && v[0] >= 10:
		return 100*100*v[0] + v[1]
	case n == 2:
		return (100*v[0] + v[1]) * 100
	case n == 1:
		return 100 * 100 * v[0]
	}
	return 0
}

func (c *Conn) backendKeyData(r *payloadReader) {
	pid := int(int32(r.uint32()))
	n := len(r.buf)
	key := r.bytes(n)
	if r.bad {
		return
	}
	const prefix = "received invalid BackendKeyData message: cancel key with length %d "
	switch {
	case n != 4 && c.protocol == protocol30:
		c.msg.appendf(prefix+"not allowed in protocol version 3.0 (must be 4 bytes)", n)
		c.fatal()
	case n < 4:
		c.msg.appendf(prefix+"is too short (minimum 4 bytes)", n)
		c.fatal()
	case n > 256:
		c.msg.appendf(prefix+"is too long (maximum 256 bytes)", n)
		c.fatal()
	default:
		c.pid, c.cancelKey = pid, append([]byte(nil), key...)
	}
}

// ---- collecting results ----

// IsBusy is PQisBusy: it interprets the input that has arrived and reports
// whether GetResult would still have to wait.
func (c *Conn) IsBusy() bool {
	c.parseInput()
	return c.async == asyncBusy && c.status != StatusBad
}

// GetResult is libpqsrv_get_result: it returns the next result of the command
// in progress, waiting for it if necessary, and nil when the command is over.
// Server errors and a broken connection are results with Status FatalError.
//
// The error is non-nil only if ctx ended while waiting; it is ctx.Err(). The
// connection is unaffected then: the command is still in progress, and can be
// cancelled and its results collected with a fresh context.
func (c *Conn) GetResult(ctx context.Context) (*Result, error) {
	for c.IsBusy() {
		select {
		case <-c.Ready():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if !c.readData() {
			break // like upstream, let getResult trip over the missing socket
		}
	}
	return c.getResult(ctx)
}

// GetResultLast is libpqsrv_get_result_last: it collects all results of the
// command and returns the last one. It is nil only if no command was in progress.
func (c *Conn) GetResultLast(ctx context.Context) (*Result, error) {
	return c.lastResult(ctx, c.GetResult)
}

func (c *Conn) lastResult(ctx context.Context, get func(context.Context) (*Result, error)) (*Result, error) {
	var last *Result
	for {
		r, err := get(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return last, nil
		}
		last = r
		if r.Status == CopyIn || r.Status == CopyOut || r.Status == CopyBoth || c.status == StatusBad {
			return last, nil
		}
	}
}

// getResult is PQgetResult.
func (c *Conn) getResult(ctx context.Context) (*Result, error) {
	c.parseInput()
	for c.async == asyncBusy {
		if !c.open.Load() {
			c.msg.appendf("invalid socket") // pqSocketCheck; users do see this line
			c.saveErrorResult()
			c.async = asyncIdle
			return c.takeResult(), nil
		}
		select {
		case <-c.Ready():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if !c.readData() {
			c.saveErrorResult()
			c.async = asyncIdle
			return c.takeResult(), nil
		}
		c.parseInput()
		if c.writeFailed && c.async == asyncBusy {
			c.msg.appendRaw(c.writeErrMsg)
			c.writeErrMsg = ""
			c.saveErrorResult()
			c.async = asyncIdle
			return c.takeResult(), nil
		}
	}
	switch c.async {
	case asyncReady:
		r := c.takeResult()
		if c.class != querySimple {
			c.class, c.query = queryNone, "" // pqCommandQueueAdvance
		}
		c.async = asyncBusy
		return r, nil
	case asyncCopyIn, asyncCopyOut, asyncCopyBoth:
		if c.status != StatusOK {
			c.saveErrorResult()
			c.async = asyncIdle
			return c.takeResult(), nil
		}
		if c.result != nil {
			return c.takeResult(), nil
		}
		return &Result{Status: map[asyncStatus]ResultStatus{
			asyncCopyIn: CopyIn, asyncCopyOut: CopyOut, asyncCopyBoth: CopyBoth}[c.async]}, nil
	}
	return nil, nil
}

// takeResult is pqPrepareAsyncResult.
func (c *Conn) takeResult() *Result {
	r := c.result
	if r == nil {
		if !c.errorResult {
			c.msg.appendf("no error text available")
		}
		if c.msg.reported >= len(c.msg.text) {
			c.msg.reported = 0
		}
		r = &Result{Status: FatalError, ErrMsg: c.msg.text[c.msg.reported:]}
	}
	if r.Status == FatalError {
		c.msg.reported = len(c.msg.text)
	}
	c.clearResult()
	return r
}

// ---- payload decoding ----

// payloadReader decodes a message payload. After an attempt to read too much
// bad is set and all reads return zero values.
type payloadReader struct {
	buf []byte
	bad bool
}

func (r *payloadReader) bytes(n int) []byte {
	if r.bad || n > len(r.buf) {
		r.bad = true
		return nil
	}
	b := r.buf[:n:n]
	r.buf = r.buf[n:]
	return b
}

func (r *payloadReader) byte() byte {
	if b := r.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *payloadReader) uint16() uint16 {
	if b := r.bytes(2); b != nil {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *payloadReader) uint32() uint32 {
	if b := r.bytes(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *payloadReader) cstring() string {
	for i, b := range r.buf {
		if b == 0 && !r.bad {
			s := string(r.buf[:i])
			r.buf = r.buf[i+1:]
			return s
		}
	}
	r.bad = true
	return ""
}

func (r *payloadReader) skip() { r.buf, r.bad = nil, false }

func hexByte(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&15]})
}

// ---- sending commands ----

// SendQuery is PQsendQuery: it starts a simple-protocol command, which may
// consist of several statements and give several results.
func (c *Conn) SendQuery(sql string) error {
	if err := c.startCommand(true, "", sql); err != nil {
		return err
	}
	return c.sendSimple(sql)
}

func (c *Conn) sendSimple(sql string) error {
	b := &outBuffer{}
	b.start(libpq.MsgQuery)
	b.cstring(sql)
	b.end()
	return c.sendCommand(b, querySimple, sql)
}

// SendQueryParams is PQsendQueryParams with parameters and results in text
// format. types may be nil or hold 0 for types the server should infer; a nil
// value is NULL.
func (c *Conn) SendQueryParams(sql string, types []uint32, vals []*string) error {
	if err := c.startCommand(true, "", sql); err != nil {
		return err
	}
	if err := c.checkParams(len(vals), types); err != nil {
		return err
	}
	b := &outBuffer{}
	b.parse("", sql, types)
	b.bindExecute("", vals)
	return c.sendCommand(b, queryExtended, sql)
}

// SendPrepare is PQsendPrepare.
func (c *Conn) SendPrepare(name, sql string, types []uint32) error {
	if err := c.startCommand(true, name, sql); err != nil {
		return err
	}
	if err := c.checkParams(len(types), types); err != nil {
		return err
	}
	b := &outBuffer{}
	b.parse(name, sql, types)
	b.sync()
	return c.sendCommand(b, queryPrepare, sql)
}

// SendQueryPrepared is PQsendQueryPrepared with text format for all values.
func (c *Conn) SendQueryPrepared(name string, vals []*string) error {
	if err := c.startCommand(true, name, ""); err != nil {
		return err
	}
	if err := c.checkParams(len(vals), nil); err != nil {
		return err
	}
	b := &outBuffer{}
	b.bindExecute(name, vals)
	return c.sendCommand(b, queryExtended, "")
}

// aheadCommand is a command whose answer comes after that of the one in progress.
type aheadCommand struct {
	class queryClass
	sql   string
}

// SendQueryAhead is SendQuery while another command is in progress: the server
// begins with it when it has finished that one, without a round trip in between.
// It is a command of its own, and runs also if the one before it fails. When the
// results of that one are collected, NextCommand goes on to it.
func (c *Conn) SendQueryAhead(sql string) error {
	switch {
	case c.status != StatusOK:
		c.msg.appendf("no connection to the server")
	case c.async == asyncIdle && len(c.ahead) == 0:
		c.msg.appendf("no command is in progress")
	case strings.IndexByte(sql, 0) >= 0:
		c.msg.appendf("command string contains a null byte")
	default:
		b := &outBuffer{}
		b.start(libpq.MsgQuery)
		b.cstring(sql)
		b.end()
		if b.tooLong {
			c.msg.appendf("cannot allocate memory for output buffer")
			break
		}
		c.write(b.buf)
		c.ahead = append(c.ahead, aheadCommand{querySimple, sql})
		return nil
	}
	return c.msg.err()
}

// NextCommand begins to read the answer of the next command sent ahead. It
// returns false if there is none, or the last one is still in progress.
func (c *Conn) NextCommand() bool {
	if c.async != asyncIdle || len(c.ahead) == 0 {
		return false
	}
	c.msg.clear()
	c.clearResult()
	c.class, c.query = c.ahead[0].class, c.ahead[0].sql
	c.ahead = c.ahead[1:]
	c.async = asyncBusy
	return true
}

// Exec is PQexec: it discards the results of an unfinished command, runs sql and
// returns its last result. The error is non-nil if the command could not be
// sent, or is ctx.Err() as for GetResult.
func (c *Conn) Exec(ctx context.Context, sql string) (*Result, error) {
	if c.class == queryNone {
		c.msg.clear()
	}
	for {
		r, err := c.getResult(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			break
		}
		switch r.Status {
		case CopyIn:
			b := &outBuffer{}
			b.start(libpq.MsgCopyFail)
			b.cstring("COPY terminated by new PQexec")
			b.end()
			if c.class != querySimple {
				b.sync()
			}
			c.write(b.buf)
			c.async = asyncBusy
		case CopyOut:
			c.async = asyncBusy
		case CopyBoth:
			c.msg.appendf("PQexec not allowed during COPY BOTH")
			return nil, c.msg.err()
		}
		if c.status == StatusBad {
			return nil, c.msg.err()
		}
	}
	if err := c.SendQuery(sql); err != nil {
		return nil, err
	}
	return c.lastResult(ctx, c.getResult)
}

// startCommand is PQsendQueryStart, plus a check for bytes that C strings
// cannot contain and that would corrupt the message.
func (c *Conn) startCommand(newQuery bool, name, sql string) error {
	if newQuery && c.class == queryNone {
		c.msg.clear()
	}
	switch {
	case c.status != StatusOK:
		c.msg.appendf("no connection to the server")
	case c.async != asyncIdle || len(c.ahead) > 0:
		c.msg.appendf("another command is already in progress")
	case strings.IndexByte(name, 0) >= 0 || strings.IndexByte(sql, 0) >= 0:
		c.msg.appendf("command string contains a null byte")
	default:
		c.clearResult()
		return nil
	}
	return c.msg.err()
}

func (c *Conn) checkParams(n int, types []uint32) error {
	if n > maxQueryParams {
		c.msg.appendf("number of parameters must be between 0 and %d", maxQueryParams)
		return c.msg.err()
	}
	if len(types) != 0 && len(types) != n {
		c.msg.appendf("%d parameter types given for %d parameters", len(types), n)
		return c.msg.err()
	}
	return nil
}

func (c *Conn) sendCommand(b *outBuffer, class queryClass, sql string) error {
	if b.tooLong {
		c.msg.appendf("cannot allocate memory for output buffer")
		return c.msg.err()
	}
	c.write(b.buf)
	c.class, c.query = class, sql
	c.async = asyncBusy
	return nil
}

// write sends buf. As in pqsecure_raw_write a failure is not reported here: the
// server may have sent the reason before it closed the connection, and that is
// what the user should see, so GetResult reads first and falls back to writeErrMsg.
func (c *Conn) write(buf []byte) {
	if c.writeFailed {
		return
	}
	if _, err := c.stream.Write(buf); err != nil {
		c.writeFailed = true
		c.writeErrMsg = c.writeFailure(err)
	}
}

// outBuffer builds frontend messages. Several of them are sent in one write.
type outBuffer struct {
	buf     []byte
	begin   int
	tooLong bool
}

func (b *outBuffer) start(typ byte) {
	b.buf = append(b.buf, typ, 0, 0, 0, 0)
	b.begin = len(b.buf) - 4
}

func (b *outBuffer) end() {
	n := len(b.buf) - b.begin
	if n > math.MaxInt32 {
		b.tooLong = true
	}
	binary.BigEndian.PutUint32(b.buf[b.begin:], uint32(n))
}

func (b *outBuffer) cstring(s string) { b.buf = append(append(b.buf, s...), 0) }
func (b *outBuffer) int16(v int)      { b.buf = binary.BigEndian.AppendUint16(b.buf, uint16(v)) }
func (b *outBuffer) int32(v uint32)   { b.buf = binary.BigEndian.AppendUint32(b.buf, v) }

func (b *outBuffer) parse(name, sql string, types []uint32) {
	b.start(libpq.MsgParse)
	b.cstring(name)
	b.cstring(sql)
	b.int16(len(types))
	for _, t := range types {
		b.int32(t)
	}
	b.end()
}

func (b *outBuffer) bindExecute(name string, vals []*string) {
	b.start(libpq.MsgBind)
	b.cstring("") // portal
	b.cstring(name)
	b.int16(0) // all parameters in text format
	b.int16(len(vals))
	for _, v := range vals {
		if v == nil {
			b.int32(math.MaxUint32)
			continue
		}
		b.int32(uint32(len(*v)))
		b.buf = append(b.buf, *v...)
	}
	b.int16(1) // one result format code, for all columns: text
	b.int16(0)
	b.end()

	b.start(libpq.MsgDescribe)
	b.buf = append(b.buf, 'P')
	b.cstring("")
	b.end()

	b.start(libpq.MsgExecute)
	b.cstring("")
	b.int32(0) // no row limit
	b.end()
	b.sync()
}

func (b *outBuffer) sync() {
	b.start(libpq.MsgSync)
	b.end()
}
