package client

import (
	"errors"
	"io"
	"math"
	"net"
	"sync"

	"github.com/goopg/goopg/internal/libpq"
)

const (
	// queueLimit bounds the bytes the reader keeps queued before it stops
	// reading and lets TCP flow control hold the server back. A single message
	// may exceed it.
	queueLimit = 1 << 20

	maxBlock = 64 << 10 // allocation unit for small payloads
)

// message is one backend message. The payload is not reused after delivery.
type message struct {
	typ     byte
	payload []byte
}

// syncLossError is a message header that cannot be right (handleSyncLoss).
type syncLossError struct {
	typ    byte
	length int32
}

func (e *syncLossError) Error() string { return "lost synchronization with server" }

// longMessage is VALID_LONG_MESSAGE_TYPE.
func longMessage(typ byte) bool {
	switch typ {
	case libpq.MsgCopyData, libpq.MsgDataRow, libpq.MsgErrorResponse, 'V',
		libpq.MsgNoticeResponse, libpq.MsgNotificationResponse, libpq.MsgRowDescription:
		return true
	}
	return false
}

// blockAllocator hands out payload memory. Small payloads share blocks, so that
// a result of many short rows costs few allocations; the block size grows from
// 1 kB so that a connection that only runs commands stays small.
type blockAllocator struct {
	block []byte
	next  int
}

func (a *blockAllocator) alloc(n int) []byte {
	if n > maxBlock/4 {
		return make([]byte, n)
	}
	if n > len(a.block) {
		a.next = min(max(2*a.next, 1<<10, 4*n), maxBlock)
		a.block = make([]byte, a.next)
	}
	p := a.block[:n:n]
	a.block = a.block[n:]
	return p
}

// payload implements libpq.FrameReader.PayloadBuffer: libpq's header sanity
// checks, and no size limit below the protocol's own.
func (a *blockAllocator) payload(typ byte, length uint32) ([]byte, error) {
	if length < 4 || length > math.MaxInt32 || length > 30000 && !longMessage(typ) {
		return nil, &syncLossError{typ, int32(length)}
	}
	return a.alloc(int(length) - 4), nil
}

// inbox is the queue between the reader goroutine and the session.
type inbox struct {
	mu     sync.Mutex
	space  sync.Cond // signalled when msgs is taken or the inbox is closed
	msgs   []message
	bytes  int
	err    error // the read error that ended the stream
	closed bool

	// signal is closed while there is something to take (messages or err) and
	// replaced when it has been taken, which makes readiness level-triggered.
	signal   chan struct{}
	signaled bool
}

func newInbox() *inbox {
	in := &inbox{signal: make(chan struct{})}
	in.space.L = &in.mu
	return in
}

func (in *inbox) notify() {
	if !in.signaled {
		in.signaled = true
		close(in.signal)
	}
}

// put queues a message, waiting for space; it returns false once the inbox is closed.
func (in *inbox) put(m message) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	for in.bytes >= queueLimit && !in.closed {
		in.space.Wait()
	}
	if in.closed {
		return false
	}
	in.msgs = append(in.msgs, m)
	in.bytes += len(m.payload) + 5
	in.notify()
	return true
}

func (in *inbox) fail(err error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.err = err
	in.notify()
}

// take returns everything queued, reusing buf for the next batch. err is
// reported only once the messages before it have been taken.
func (in *inbox) take(buf []message) (msgs []message, err error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	msgs = in.msgs
	if len(msgs) == 0 {
		return nil, in.err
	}
	in.msgs = buf[:0]
	in.bytes = 0
	in.space.Signal()
	if in.err == nil && in.signaled {
		in.signaled = false
		in.signal = make(chan struct{})
	}
	return msgs, nil
}

func (in *inbox) ready() <-chan struct{} {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.signal
}

func (in *inbox) close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closed = true
	in.space.Signal()
}

// readLoop is the reader goroutine. It ends on the first read error, which for
// a closed connection is the one Close provokes.
func readLoop(fr *libpq.FrameReader, in *inbox) {
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			in.fail(err)
			return
		}
		if !in.put(message{f.Type, f.Payload}) {
			return
		}
	}
}

// socket is the raw connection. It remembers whether the peer closed it, since
// crypto/tls reports a close_notify and a bare EOF alike.
type socket struct {
	net.Conn
	sawEOF bool // only touched by the reading goroutine, or after it reported an error
}

func (s *socket) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		s.sawEOF = true
	}
	return n, err
}
