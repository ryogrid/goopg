package replication

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
)

// TestSQLDecodingStart: with confirmed_flush_lsn ahead of restart_lsn, SQL
// decoding reads WAL from restart_lsn but returns only what follows
// confirmed_flush_lsn, and logs both positions with CreateDecodingContext's
// text. A call refused before decoding starts logs nothing. M0149-0083a.
func TestSQLDecodingStart(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := xlog.NewWriter(xlog.Config{WALDir: walDir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	slots, err := xlog.OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	const db = 5
	emit := func(content string) uint64 {
		t.Helper()
		rec, err := xlog.EncodeLogicalMessagePG(0, xlog.LogicalMessage{DBOid: db, Prefix: "p", Content: []byte(content)})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.Append(rec); err != nil {
			t.Fatal(err)
		}
		if err := w.FlushUpTo(w.WrittenLSN()); err != nil { // decoding stops at the flush position
			t.Fatal(err)
		}
		return w.WrittenLSN()
	}
	restart := emit("before-the-slot")
	if _, err := slots.CreateLogical("lo", "pgoutput", 5, restart); err != nil {
		t.Fatal(err)
	}
	confirmed := emit("confirmed")
	emit("new")
	if err := slots.AdvanceLogicalFeedback("lo", confirmed, restart); err != nil {
		t.Fatal(err)
	}
	if sl, _ := slots.Get("lo"); sl.RestartLSN != restart || sl.ConfirmedFlushLSN != confirmed || restart == confirmed {
		t.Fatalf("slot = %+v, want restart %d and confirmed %d", sl, restart, confirmed)
	}

	var buf bytes.Buffer
	h := &Handler{cfg: Config{WAL: w, Slots: slots, WALDirPath: walDir, Catalog: catalog.NewInMemory(),
		Logger: slog.New(slog.NewTextHandler(&buf, nil))}}
	if _, err := h.SQLSlotChanges(41, "lo", true, true, []string{"messages"}, db, 0); err == nil {
		t.Error("an odd option list succeeded")
	}
	if buf.Len() != 0 {
		t.Errorf("a refused call logged %q", buf.String())
	}

	rows, err := h.SQLSlotChanges(41, "lo", true, true, []string{"messages", "true"}, db, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !bytes.HasSuffix(rows[0].Data, []byte("new")) {
		t.Errorf("rows = %+v, want only the message after confirmed_flush_lsn", rows)
	}
	want := fmt.Sprintf(`starting logical decoding for slot \"lo\"\nDETAIL:  Streaming transactions committing after %s, reading WAL from %s.`,
		formatLSN(confirmed), formatLSN(restart))
	if got := buf.String(); strings.Count(got, want) != 1 || !strings.Contains(got, "level=INFO") {
		t.Errorf("log = %q, want one line with %q", got, want)
	}
}
