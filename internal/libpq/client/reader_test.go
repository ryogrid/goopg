package client

import (
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

func frame(typ byte, payload string) string {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(payload)+4))
	return string(typ) + string(n[:]) + payload
}

// chunks returns its text in pieces of random size.
type chunks struct {
	text string
	rnd  *rand.Rand
	max  int
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.text == "" {
		return 0, io.EOF
	}
	n := min(1+c.rnd.Intn(c.max), len(c.text), len(p))
	copy(p, c.text[:n])
	c.text = c.text[n:]
	return n, nil
}

// Messages of all sizes come through whole, wherever the reads end, and what was
// taken before is not overwritten.
func TestReadLoopKeepsMessages(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for _, most := range []int{1, 7, 1000, 8192, 1 << 20} {
		var stream strings.Builder
		var want []string
		for i := range 400 {
			size := rnd.Intn(60)
			switch i % 40 {
			case 7:
				size = maxBlock - 5 + rnd.Intn(10)
			case 21:
				size = 3 * maxBlock
			case 33:
				size = 0
			}
			if most == 1 && size > 100 {
				size = 100
			}
			want = append(want, strings.Repeat(string(rune('a'+i%26)), size))
			stream.WriteString(frame(libpq.MsgDataRow, want[i]))
		}
		in := newInbox()
		go readLoop(&chunks{stream.String() + "D\x00", rnd, most}, in)
		var got []message
		for {
			msgs, err := in.take(nil)
			got = append(got, msgs...)
			if err != nil {
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("reads of %d: %v at the end", most, err)
				}
				break
			}
			<-in.ready()
		}
		if len(got) != len(want) {
			t.Fatalf("reads of %d: %d messages, want %d", most, len(got), len(want))
		}
		for i, m := range got {
			if m.typ != libpq.MsgDataRow || string(m.payload) != want[i] {
				t.Fatalf("reads of %d: message %d of %d bytes is damaged", most, i, len(want[i]))
			}
		}
	}
}

// The rows of a result wake nobody before its end, but a full queue does.
func TestRowsAloneAreNotReady(t *testing.T) {
	in := newInbox()
	ready := func() bool {
		select {
		case <-in.ready():
			return true
		default:
			return false
		}
	}
	row := message{libpq.MsgDataRow, make([]byte, 1000)}
	in.put(message{typ: libpq.MsgRowDescription}, row)
	if ready() {
		t.Error("ready after one row")
	}
	in.put(row, message{typ: libpq.MsgCommandComplete})
	if !ready() {
		t.Error("not ready at the end of the result")
	}
	if msgs, _ := in.take(nil); len(msgs) != 4 {
		t.Errorf("%d messages", len(msgs))
	}
	in.put(message{typ: libpq.MsgNoticeResponse})
	if !ready() {
		t.Error("not ready after a notice")
	}
	in.take(nil)
	for in.bytes < queueLimit {
		if ready() {
			t.Fatal("ready before the queue is full")
		}
		in.put(row)
	}
	if !ready() {
		t.Error("a full queue is not ready")
	}
}
