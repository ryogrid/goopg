package xlog

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// subxactAbortRecorder records the (xid, subxid) of each stream abort.
type subxactAbortRecorder struct {
	streamRecorder
	aborts [][2]storage.TransactionID
}

func (p *subxactAbortRecorder) StreamAbort(xid, subxid storage.TransactionID, lsn uint64) error {
	p.aborts = append(p.aborts, [2]storage.TransactionID{xid, subxid})
	return p.streamRecorder.StreamAbort(xid, subxid, lsn)
}

func subxactInsert(lsn uint64) Change {
	return Change{Kind: ChangeInsert, LSN: lsn, Rel: storage.RelFileNode{DBOid: 1, RelOid: 16600}, NewTuple: bytes.Repeat([]byte{byte(lsn)}, 8)}
}

func changeLSNs(cs []Change) []uint64 {
	var out []uint64
	for _, c := range cs {
		out = append(out, c.LSN)
	}
	return out
}

// TestDecoderCommitsSubtransactionChanges pins M0149-0064 against PG 18.3's
// ReorderBufferCommitChild: a change made inside a SAVEPOINT carries the
// subtransaction's xid, and the top-level commit must emit it — in WAL
// order with the top-level changes — whether the decoder learned the
// parent while decoding (the TOPLEVEL_XID block / goopg's resolver) or
// only from the commit record's subxact list. Before, the subtransaction's
// changes sat under their own xid and were never sent: a goopg subscriber
// of `BEGIN; INSERT 1; SAVEPOINT s; INSERT 2; COMMIT` received only row 1.
func TestDecoderCommitsSubtransactionChanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resolver bool
	}{{"commit-record-subxacts", false}, {"resolver", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := &recordingPlugin{}
			d := NewDecoder(p)
			if tc.resolver {
				d.SetTopLevelResolver(func(x storage.TransactionID) storage.TransactionID {
					if x == 21 || x == 22 {
						return 20
					}
					return x
				})
			}
			d.ApplyChange(20, subxactInsert(1))
			d.ApplyChange(21, subxactInsert(2))
			d.ApplyChange(20, subxactInsert(3))
			d.ApplyChange(22, subxactInsert(4))
			if err := d.ApplyCommitSubxactsAt(20, []storage.TransactionID{21, 22}, 90, 100, 0); err != nil {
				t.Fatal(err)
			}
			if got, want := changeLSNs(p.changes), []uint64{1, 2, 3, 4}; !reflect.DeepEqual(got, want) {
				t.Fatalf("committed changes = %v, want %v (calls %v)", got, want, p.calls)
			}
			if got := []storage.TransactionID{p.changes[0].SubXID, p.changes[1].SubXID, p.changes[2].SubXID, p.changes[3].SubXID}; !reflect.DeepEqual(got, []storage.TransactionID{0, 21, 0, 22}) {
				t.Errorf("SubXID tags = %v, want [0 21 0 22]", got)
			}
			if d.Active() != 0 {
				t.Errorf("reorder buffer still holds %d transactions after the commit", d.Active())
			}
		})
	}
}

// TestDecoderSubtransactionAbort pins ROLLBACK TO SAVEPOINT's abort
// record (xl_xid = the subxid, its subxacts = the children rolled back
// with it): only those changes are dropped, and a transaction already
// streamed gets a stream abort naming the subtransaction
// (ReorderBufferAbort on a subtxn → stream_abort_cb(toptxn, subxid)).
func TestDecoderSubtransactionAbort(t *testing.T) {
	resolver := func(x storage.TransactionID) storage.TransactionID {
		if x >= 31 && x <= 33 {
			return 30
		}
		return x
	}

	p := &recordingPlugin{}
	d := NewDecoder(p)
	d.SetTopLevelResolver(resolver)
	d.ApplyChange(30, subxactInsert(1))
	d.ApplyChange(31, subxactInsert(2))
	d.ApplyChange(32, subxactInsert(3)) // child of 31
	d.ApplyChange(33, subxactInsert(4))
	if err := d.ApplyAbortSubxactsAt(31, []storage.TransactionID{32}, 50); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyCommitSubxactsAt(30, []storage.TransactionID{33}, 90, 100, 0); err != nil {
		t.Fatal(err)
	}
	if got, want := changeLSNs(p.changes), []uint64{1, 4}; !reflect.DeepEqual(got, want) {
		t.Fatalf("committed changes = %v, want %v", got, want)
	}

	// Streaming (debug_logical_replication_streaming = immediate): the
	// subtransaction's changes stream under the top-level xid, tagged with
	// their own, and its abort is a stream abort (30, 31).
	sp := &subxactAbortRecorder{}
	d = NewDecoder(sp)
	d.SetTopLevelResolver(resolver)
	d.SetStreaming(1, true)
	d.ApplyChange(30, subxactInsert(1))
	d.ApplyChange(31, subxactInsert(2))
	d.ApplyChange(31, subxactInsert(3))
	if err := d.takeStreamErr(); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyAbortSubxactsAt(31, nil, 50); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyCommitSubxactsAt(30, nil, 90, 100, 0); err != nil {
		t.Fatal(err)
	}
	if want := [][2]storage.TransactionID{{30, 31}}; !reflect.DeepEqual(sp.aborts, want) {
		t.Errorf("stream aborts = %v, want %v (calls %v)", sp.aborts, want, sp.calls)
	}
	if len(sp.changes) < 2 || sp.changes[0].SubXID != 0 || sp.changes[1].SubXID != 31 {
		t.Errorf("streamed changes = %+v, want the second tagged SubXID 31", sp.changes)
	}
	if sp.calls[len(sp.calls)-1] != "StreamCommit" {
		t.Errorf("calls = %v, want a final StreamCommit", sp.calls)
	}
}

// TestPgOutputStreamsSubtransactionXid pins pgoutput_change's streamed
// xid: a subtransaction's change carries the subtransaction's xid
// (xid = change->txn->xid), which the subscriber needs to discard it on a
// stream abort naming that subxid.
func TestPgOutputStreamsSubtransactionXid(t *testing.T) {
	p := &PgOutput{streaming: true}
	var buf bytes.Buffer
	p.w = &buf
	p.inStream, p.streamXid = true, 40
	p.changeXid = 41
	if _, err := p.writeChange([]byte{'I', 0xAA}); err != nil {
		t.Fatal(err)
	}
	p.changeXid = 0
	if _, err := p.writeChange([]byte{'I', 0xBB}); err != nil {
		t.Fatal(err)
	}
	want := []byte{'I', 0, 0, 0, 41, 0xAA, 'I', 0, 0, 0, 40, 0xBB}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("stream change frames = % x, want % x", buf.Bytes(), want)
	}
}
