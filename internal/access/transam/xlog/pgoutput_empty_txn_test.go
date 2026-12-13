package xlog

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// TestPgOutputSkipsEmptyTransactions pins pgoutput's empty-transaction rule
// (pgoutput_send_begin, pgoutput_commit_txn): the BEGIN waits for the first
// message that is sent, and a transaction that sends nothing has no COMMIT
// either and is reported as skipped. A streamed or two-phase transaction is
// never held back. M0149-0080i.
func TestPgOutputSkipsEmptyTransactions(t *testing.T) {
	cols := []catalog.Column{{Name: "id", Type: catalog.Type{Name: "int4"}, Ordinal: 0}}
	snap, rel := snapshotForRel(t, "items", cols)
	tup := storage.NewHeapTuple(1, 0, []byte{7, 0, 0, 0})
	tup.Header.SetNatts(1)
	row, err := tup.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	insert := Change{Kind: ChangeInsert, Rel: rel, NewTuple: row}

	for _, tc := range []struct {
		name    string
		filter  RelationFilter
		run     func(p *PgOutput) error
		want    string
		skipped int
	}{
		{"no changes", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.Commit(5, 10))
		}, "", 1},
		{"unpublished table", truncateOnlyFilter{}, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.Change(insert), p.Commit(5, 10))
		}, "", 1},
		{"delete without an old tuple", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.Change(Change{Kind: ChangeDelete, Rel: rel}), p.Commit(5, 10))
		}, "", 1},
		{"two changes, then an empty transaction", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.Change(insert), p.Change(insert), p.Commit(5, 10),
				p.Begin(6, 20), p.Commit(6, 20))
		}, "BRIIC", 1},
		{"truncate", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.Change(Change{Kind: ChangeTruncate, Relids: []uint32{rel.RelOid}}), p.Commit(5, 10))
		}, "BRTC", 0},
		{"transactional message", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.LogicalMessage(5, 9, true, "p", nil), p.Commit(5, 10))
		}, "BMC", 0},
		{"non-transactional message", nil, func(p *PgOutput) error {
			return errors.Join(p.Begin(5, 10), p.LogicalMessage(5, 9, false, "p", nil), p.Commit(5, 10))
		}, "M", 1},
		{"empty stream", nil, func(p *PgOutput) error {
			return errors.Join(p.StreamStart(5, true), p.StreamStop(), p.StreamCommit(5, 10))
		}, "SEc", 0},
		{"streamed change", nil, func(p *PgOutput) error {
			return errors.Join(p.StreamStart(5, true), p.Change(insert), p.StreamStop(), p.StreamCommit(5, 10))
		}, "SRIEc", 0},
		{"empty prepared transaction", nil, func(p *PgOutput) error {
			return errors.Join(p.BeginPrepare(5, 10, 11, 0, "g"), p.Prepare(5, 10, 11, 0, "g"))
		}, "bP", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &msgWriter{}
			p := NewPgOutput(snap, out)
			p.SetMessages(true)
			if tc.filter != nil {
				p.SetFilter(tc.filter)
			}
			var log bytes.Buffer
			p.SetLogger(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
			skipped := 0
			p.SetSkippedHook(func() error { skipped++; return nil })
			if err := tc.run(p); err != nil {
				t.Fatal(err)
			}
			var kinds strings.Builder
			for _, m := range out.msgs {
				kinds.WriteByte(m[0])
			}
			if kinds.String() != tc.want || skipped != tc.skipped {
				t.Errorf("sent %q with %d skipped, want %q with %d", kinds.String(), skipped, tc.want, tc.skipped)
			}
			// Each one is logged to the given logger, with its xid.
			if n := strings.Count(log.String(), "skipped replication of an empty transaction with XID: "); n != tc.skipped {
				t.Errorf("%d skip messages, want %d: %s", n, tc.skipped, log.String())
			}
		})
	}

	// A failure to report the skipped transaction ends the stream.
	p := NewPgOutput(snap, &msgWriter{})
	boom := errors.New("boom")
	p.SetSkippedHook(func() error { return boom })
	if err := errors.Join(p.Begin(5, 10), p.Commit(5, 10)); !errors.Is(err, boom) {
		t.Errorf("Commit = %v, want the hook's error", err)
	}
}
