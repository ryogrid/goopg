package postmaster

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// A client that finds no free slot is told so; it does not just lose the
// connection.
func TestTooManyClients(t *testing.T) {
	mgr := transam.NewManager()
	for range transam.ConnSlotCount {
		if _, err := mgr.AcquireConnSlot(); err != nil {
			break
		}
	}
	srv := New(Config{
		Address: "127.0.0.1:0",
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Catalog: catalog.NewInMemory(),
		TxnMgr:  mgr,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Run(ctx) }()
	defer func() { cancel(); <-done }()
	<-srv.Ready()

	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	writeStartupPacket(t, conn, map[string]string{"user": "postgres", "database": "postgres"})
	r := libpq.NewFrameReader(conn)
	for {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("no error message: %v", err)
		}
		if f.Type != libpq.MsgErrorResponse {
			continue
		}
		got := decodeFields(t, f.Payload)
		if got[libpq.FieldSeverity] != "FATAL" || got[libpq.FieldSQLState] != string(errcodes.TooManyConnections) ||
			got[libpq.FieldMessage] != "sorry, too many clients already" {
			t.Fatalf("got %v", got)
		}
		return
	}
}
