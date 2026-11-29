package xlog

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// twoPhaseRecorder records the two-phase callbacks too.
type twoPhaseRecorder struct{ recordingPlugin }

func (p *twoPhaseRecorder) BeginPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	p.calls = append(p.calls, "BeginPrepare("+gid+")")
	return nil
}
func (p *twoPhaseRecorder) Prepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	p.calls = append(p.calls, "Prepare("+gid+")")
	return nil
}
func (p *twoPhaseRecorder) CommitPrepared(xid storage.TransactionID, commitLSN, endLSN uint64, commitTime int64, gid string) error {
	p.calls = append(p.calls, "CommitPrepared("+gid+")")
	return nil
}
func (p *twoPhaseRecorder) RollbackPrepared(xid storage.TransactionID, prepareEndLSN, endLSN uint64, prepareTime, rollbackTime int64, gid string) error {
	p.calls = append(p.calls, "RollbackPrepared("+gid+")")
	return nil
}

// TestDecoderTwoPhase pins M0149-0068a against PG 18.3's DecodePrepare /
// ReorderBufferFinishPrepared: with two-phase decoding a prepared
// transaction goes out at its PREPARE (begin_prepare, changes, prepare) and
// its finish is commit_prepared / rollback_prepared; a PREPARE before
// two_phase_at is replayed at its COMMIT PREPARED; one already sent before a
// restart is not sent again but still gets commit_prepared; a finish of an
// unknown transaction sends nothing. Without two-phase decoding the
// transaction decodes at COMMIT PREPARED as a plain one.
func TestDecoderTwoPhase(t *testing.T) {
	ins := func(lsn uint64) Change {
		return Change{Kind: ChangeInsert, LSN: lsn, Rel: storage.RelFileNode{DBOid: 1, RelOid: 16700}, NewTuple: bytes.Repeat([]byte{1}, 8)}
	}
	cases := []struct {
		name       string
		twoPhase   bool
		at, skip   uint64
		rollback   bool
		want       []string
		wantAtPrep int // calls emitted by the PREPARE alone
	}{
		{name: "prepare-then-commit", twoPhase: true, at: 10,
			want: []string{"BeginPrepare(g)", "Change", "Prepare(g)", "CommitPrepared(g)"}, wantAtPrep: 3},
		{name: "prepare-then-rollback", twoPhase: true, at: 10, rollback: true,
			want: []string{"BeginPrepare(g)", "Change", "Prepare(g)", "RollbackPrepared(g)"}, wantAtPrep: 3},
		{name: "prepare-before-two_phase_at", twoPhase: true, at: 500,
			want: []string{"BeginPrepare(g)", "Change", "Prepare(g)", "CommitPrepared(g)"}, wantAtPrep: 0},
		{name: "prepare-already-sent", twoPhase: true, at: 10, skip: 250,
			want: []string{"CommitPrepared(g)"}, wantAtPrep: 0},
		{name: "no-two-phase", twoPhase: false,
			want: []string{"Begin", "Change", "Commit"}, wantAtPrep: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &twoPhaseRecorder{}
			d := NewDecoder(p)
			d.SetTwoPhase(tc.twoPhase, tc.at)
			d.SetSkipThrough(tc.skip)
			d.ApplyChange(40, ins(100))
			if err := d.ApplyPrepareAt(40, nil, "g", 200, 240, 1); err != nil {
				t.Fatal(err)
			}
			if len(p.calls) != tc.wantAtPrep {
				t.Errorf("after PREPARE: calls = %v, want %d", p.calls, tc.wantAtPrep)
			}
			var err error
			if tc.rollback {
				err = d.ApplyRollbackPreparedAt(40, nil, 340, 2)
			} else {
				err = d.ApplyCommitPreparedAt(40, nil, 300, 340, 2)
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p.calls, tc.want) {
				t.Errorf("calls = %v\nwant %v", p.calls, tc.want)
			}
			if d.Active() != 0 {
				t.Errorf("reorder buffer still holds %d transactions", d.Active())
			}
		})
	}

	// A COMMIT PREPARED of a transaction the decoder never saw prepared.
	p := &twoPhaseRecorder{}
	d := NewDecoder(p)
	d.SetTwoPhase(true, 10)
	if err := d.ApplyCommitPreparedAt(41, nil, 300, 340, 2); err != nil {
		t.Fatal(err)
	}
	if len(p.calls) != 0 {
		t.Errorf("unknown prepared transaction: calls = %v, want none", p.calls)
	}
}

// TestPgOutputTwoPhaseMessages pins the wire format of proto.c's
// logicalrep_write_begin_prepare / _prepare / _commit_prepared /
// _rollback_prepared.
func TestPgOutputTwoPhaseMessages(t *testing.T) {
	var buf bytes.Buffer
	p := &PgOutput{w: &buf}
	be := func(n int, v uint64) []byte {
		out := make([]byte, n)
		for i := n - 1; i >= 0; i-- {
			out[i] = byte(v)
			v >>= 8
		}
		return out
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	gid := append([]byte("g1"), 0)
	for _, tc := range []struct {
		name string
		emit func() error
		want []byte
	}{
		{"begin_prepare", func() error { return p.BeginPrepare(7, 0x10, 0x20, 0x30, "g1") },
			cat([]byte{'b'}, be(8, 0x10), be(8, 0x20), be(8, 0x30), be(4, 7), gid)},
		{"prepare", func() error { return p.Prepare(7, 0x10, 0x20, 0x30, "g1") },
			cat([]byte{'P', 0}, be(8, 0x10), be(8, 0x20), be(8, 0x30), be(4, 7), gid)},
		{"commit_prepared", func() error { return p.CommitPrepared(7, 0x40, 0x50, 0x60, "g1") },
			cat([]byte{'K', 0}, be(8, 0x40), be(8, 0x50), be(8, 0x60), be(4, 7), gid)},
		{"rollback_prepared", func() error { return p.RollbackPrepared(7, 0x20, 0x50, 0x30, 0x60, "g1") },
			cat([]byte{'r', 0}, be(8, 0x20), be(8, 0x50), be(8, 0x30), be(8, 0x60), be(4, 7), gid)},
		// logicalrep_write_stream_prepare: logicalrep_write_prepare_common
		// with LOGICAL_REP_MSG_STREAM_PREPARE. M0149-0069.
		{"stream_prepare", func() error { return p.StreamPrepare(7, 0x10, 0x20, 0x30, "g1") },
			cat([]byte{'p', 0}, be(8, 0x10), be(8, 0x20), be(8, 0x30), be(4, 7), gid)},
	} {
		buf.Reset()
		if err := tc.emit(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf.Bytes(), tc.want) {
			t.Errorf("%s = % x\nwant % x", tc.name, buf.Bytes(), tc.want)
		}
	}
}

// TestSlotStateKeepsTwoPhase pins ReplicationSlotPersistentData's two_phase
// and two_phase_at: a slot that decodes prepared transactions must still do
// so, from the same point, after a restart.
func TestSlotStateKeepsTwoPhase(t *testing.T) {
	in := &Slot{Name: "s2pc", Kind: SlotLogical, Plugin: "pgoutput", Database: "postgres", RestartLSN: 0x100, ConfirmedFlushLSN: 0x180, TwoPhase: true, TwoPhaseAt: 0x150}
	out, err := unmarshalSlotBinary(marshalSlotBinary(in), "s2pc")
	if err != nil {
		t.Fatal(err)
	}
	if !out.TwoPhase || out.TwoPhaseAt != 0x150 || out.Kind != SlotLogical || out.Plugin != "pgoutput" {
		t.Errorf("round trip = %+v", out)
	}
}

// streamTwoPhaseRecorder streams and decodes prepared transactions.
type streamTwoPhaseRecorder struct{ streamRecorder }

func (p *streamTwoPhaseRecorder) BeginPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	p.calls = append(p.calls, "BeginPrepare("+gid+")")
	return nil
}
func (p *streamTwoPhaseRecorder) Prepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	p.calls = append(p.calls, "Prepare("+gid+")")
	return nil
}
func (p *streamTwoPhaseRecorder) CommitPrepared(xid storage.TransactionID, commitLSN, endLSN uint64, commitTime int64, gid string) error {
	p.calls = append(p.calls, "CommitPrepared("+gid+")")
	return nil
}
func (p *streamTwoPhaseRecorder) RollbackPrepared(xid storage.TransactionID, prepareEndLSN, endLSN uint64, prepareTime, rollbackTime int64, gid string) error {
	p.calls = append(p.calls, "RollbackPrepared("+gid+")")
	return nil
}
func (p *streamTwoPhaseRecorder) StreamPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	p.calls = append(p.calls, "StreamPrepare("+gid+")")
	return nil
}

// TestDecoderStreamPrepare pins M0149-0069 against PG 18.3's
// ReorderBufferPrepare of a streamed transaction (stream_prepare_cb): a
// prepared transaction that was streamed sends the changes queued since
// its last segment as a final segment and then stream_prepare — not
// begin_prepare / prepare — and its COMMIT PREPARED is still
// commit_prepared. A prepared transaction that was never streamed keeps
// begin_prepare / prepare.
func TestDecoderStreamPrepare(t *testing.T) {
	rel := storage.RelFileNode{DBOid: 1, RelOid: 16800}
	ins := func(lsn uint64) Change {
		return Change{Kind: ChangeInsert, LSN: lsn, Rel: rel, NewTuple: bytes.Repeat([]byte{1}, 100)}
	}
	limit := 2 * changeSize(ins(0))

	p := &streamTwoPhaseRecorder{}
	d := NewDecoder(p)
	d.SetTwoPhase(true, 10)
	d.SetStreaming(limit, false)
	d.ApplyChange(50, ins(100))
	d.ApplyChange(50, ins(110)) // over the limit: streamed
	d.ApplyChange(50, ins(120))
	if err := d.takeStreamErr(); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyPrepareAt(50, nil, "g", 200, 240, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyCommitPreparedAt(50, nil, 300, 340, 2); err != nil {
		t.Fatal(err)
	}
	want := []string{"StreamStart(first)", "Change", "Change", "StreamStop", "StreamStart", "Change", "StreamStop", "StreamPrepare(g)", "CommitPrepared(g)"}
	if !reflect.DeepEqual(p.calls, want) {
		t.Errorf("streamed prepare: calls = %v\nwant %v", p.calls, want)
	}

	p.calls = nil
	d.ApplyChange(51, ins(400))
	if err := d.ApplyPrepareAt(51, nil, "h", 500, 540, 3); err != nil {
		t.Fatal(err)
	}
	if want = []string{"BeginPrepare(h)", "Change", "Prepare(h)"}; !reflect.DeepEqual(p.calls, want) {
		t.Errorf("small prepared transaction: calls = %v, want %v", p.calls, want)
	}
}
