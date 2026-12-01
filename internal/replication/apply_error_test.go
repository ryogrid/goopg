package replication

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
)

// streamBytes builds what a publisher sends before it closes the connection.
func streamBytes(t *testing.T, types ...byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	fw := libpq.NewFrameWriter(&buf)
	for _, typ := range types {
		var payload []byte
		switch typ {
		case libpq.MsgCommandComplete:
			payload = []byte("COPY 0\x00")
		case libpq.MsgErrorResponse:
			payload = []byte("SFATAL\x00C57P01\x00Mterminated\x00\x00")
		}
		if err := fw.WriteFrame(typ, payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := fw.Flush(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestStreamEndIsApplyError pins which ends of a stream PG's start_apply
// counts. Only CopyDone ends it cleanly, even though the connection then
// closes. The bare CommandComplete of a walsender that shuts down is counted:
// walrcv_endstreaming fails after it (seen with PG 18.3). So are a connection
// that just closes and an ErrorResponse. Each case runs many times: the loop
// used to choose at random between a frame it had received and the closed
// connection. M0149-0082a.
func TestStreamEndIsApplyError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		frames  []byte
		counted bool
	}{
		{"CopyDone", []byte{libpq.MsgCopyDone}, false},
		{"walsender shutdown", []byte{libpq.MsgCommandComplete}, true},
		{"CopyDone then CommandComplete", []byte{libpq.MsgCopyDone, libpq.MsgCommandComplete}, false},
		{"connection closed", nil, true},
		{"ErrorResponse", []byte{libpq.MsgErrorResponse}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := streamBytes(t, tc.frames...)
			for i := 0; i < 300; i++ {
				rec := NewLogicalReceiver(LogicalReceiverConfig{Apply: executor.NewApplyWorker(nil, nil, nil), StatusInterval: time.Hour})
				rec.r = libpq.NewFrameReader(bytes.NewReader(data))
				err := rec.streamFrames(context.Background())
				var ae *applyLoopError
				if got := errors.As(err, &ae); got != tc.counted {
					t.Fatalf("run %d: err = %v, counted = %v, want %v", i, err, got, tc.counted)
				}
				if !tc.counted && err != io.EOF {
					t.Fatalf("run %d: err = %v, want io.EOF", i, err)
				}
				if tc.name != "ErrorResponse" && !errors.Is(err, io.EOF) {
					t.Fatalf("run %d: err = %v does not match io.EOF, so Run would wait before it reconnects", i, err)
				}
			}
		})
	}
}

// TestApplyErrorCountedOnce: Run reports a failure in the streaming loop
// once, and the failed connection attempts after it are not counted (PG
// connects before start_apply). M0149-0082a.
func TestApplyErrorCountedOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, server := net.Pipe()
	defer server.Close()
	data := streamBytes(t, libpq.MsgErrorResponse)
	counted := 0
	rec := NewLogicalReceiver(LogicalReceiverConfig{
		PrimaryAddr:    "127.0.0.1:1", // refused: every attempt after the first fails
		SlotName:       "s",
		Publications:   []string{"p"},
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
		StatusInterval: time.Hour,
		Apply:          executor.NewApplyWorker(nil, nil, nil),
		OnApplyError:   func() { counted++ },
	})
	rec.conn, rec.r = client, libpq.NewFrameReader(bytes.NewReader(data))
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	time.Sleep(100 * time.Millisecond) // enough for many refused attempts
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the receiver did not stop")
	}
	if counted != 1 {
		t.Errorf("%d errors counted, want 1", counted)
	}
}
