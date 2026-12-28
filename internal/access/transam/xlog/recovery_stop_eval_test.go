package xlog

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestEvaluateRecoveryStopLSNAndImmediate pins the shared
// recoveryStopsBefore/After verdict a standby's replay and archive recovery
// both use: an LSN target stops at the first record whose ReadRecPtr reaches
// it, after it when inclusive and before it otherwise; 'immediate' stops
// after the record that makes recovery consistent and never before.
// M0149-0023b.
func TestEvaluateRecoveryStopLSNAndImmediate(t *testing.T) {
	framed, err := EncodeXactCommitPGWithRelsAt(1000, storage.TransactionID(900), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	rec := Record{StartLSN: 0x3000101, EndLSN: 0x3000140}
	dir := t.TempDir()
	w, err := NewWriter(Config{WALDir: dir, SegmentSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Append(framed); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	recs, err := ReadSegmentRecords(dir, 0, 1<<20)
	if err != nil || len(recs) == 0 {
		t.Fatalf("read back: %v (%d records)", err, len(recs))
	}
	rec.XLog = recs[len(recs)-1].XLog

	if ev, hit := evaluateStop(RecoveryStop{Set: true, LSN: 0x3000100, Inclusive: true}, rec, false); !hit || ev.Kind != StopAtLSN || !ev.After || ev.LSN != 0x3000100 {
		t.Errorf("inclusive LSN: %+v hit=%v", ev, hit)
	}
	if ev, hit := evaluateStop(RecoveryStop{Set: true, LSN: 0x3000100}, rec, false); !hit || ev.After {
		t.Errorf("exclusive LSN: %+v hit=%v; want stop before", ev, hit)
	}
	if _, hit := evaluateStop(RecoveryStop{Set: true, LSN: 0x3000200, Inclusive: true}, rec, false); hit {
		t.Error("LSN past the record: hit")
	}
	if _, hit := evaluateStop(RecoveryStop{Immediate: true}, rec, false); hit {
		t.Error("immediate before consistency: hit")
	}
	if ev, hit := evaluateStop(RecoveryStop{Immediate: true}, rec, true); !hit || !ev.After || ev.Kind != StopAtImmediate {
		t.Errorf("immediate at consistency: %+v hit=%v", ev, hit)
	}
	if ev, hit := evaluateStop(RecoveryStop{XidSet: true, Xid: 900, Inclusive: true}, rec, false); !hit || ev.Xid != 900 || !ev.IsCommit ||
		ev.Result().StopMessage() == "" {
		t.Errorf("xid: %+v hit=%v", ev, hit)
	}
}

// evaluateStop asks StopsBefore and StopsAfter as redo does, for a record with
// which recovery becomes consistent if consistent is set.
func evaluateStop(stop RecoveryStop, rec Record, consistent bool) (StopEval, bool) {
	if ev, hit := stop.StopsBefore(rec, false); hit {
		return ev, true
	}
	return stop.StopsAfter(rec, consistent)
}

// TestRecoveryStopsRules: what differs from one record to the next. Records
// with the time of the target belong to an inclusive target, a prepared
// transaction is known by its own xid, and 'immediate' stops in front of a
// record if the server was consistent already.
func TestRecoveryStopsRules(t *testing.T) {
	xact := func(op uint8, xid uint32, at int64, prepared uint32) Record {
		main := binary.LittleEndian.AppendUint64(nil, uint64(at))
		if prepared != 0 {
			op |= xlogXactHasInfo
			main = binary.LittleEndian.AppendUint32(main, xactXinfoHasTwophase)
			main = binary.LittleEndian.AppendUint32(main, prepared)
		}
		x := &XLogDecodedRecord{MainData: main}
		x.Header.Rmid, x.Header.Info, x.Header.XID = RmgrXact, op, xid
		return Record{StartLSN: 0x101, EndLSN: 0x140, XLog: x}
	}
	const never, before, after = "", "before", "after"
	for _, c := range []struct {
		name       string
		stop       RecoveryStop
		rec        Record
		consistent bool
		want       string
	}{
		{"time inclusive, same", RecoveryStop{TimeSet: true, Time: 50, Inclusive: true}, xact(xlogXactCommit, 9, 50, 0), true, never},
		{"time inclusive, later", RecoveryStop{TimeSet: true, Time: 50, Inclusive: true}, xact(xlogXactAbort, 9, 51, 0), true, before},
		{"time exclusive, same", RecoveryStop{TimeSet: true, Time: 50}, xact(xlogXactCommit, 9, 50, 0), true, before},
		{"time exclusive, earlier", RecoveryStop{TimeSet: true, Time: 50}, xact(xlogXactCommit, 9, 49, 0), true, never},
		{"time, commit prepared", RecoveryStop{TimeSet: true, Time: 50, Inclusive: true}, xact(xlogXactCommitPrepared, 0, 51, 7), true, before},
		{"xid, commit prepared", RecoveryStop{XidSet: true, Xid: 7, Inclusive: true}, xact(xlogXactCommitPrepared, 0, 1, 7), true, after},
		{"xid, abort prepared", RecoveryStop{XidSet: true, Xid: 7}, xact(xlogXactAbortPrepared, 0, 1, 7), true, before},
		{"xid, prepare", RecoveryStop{XidSet: true, Xid: 7, Inclusive: true}, xact(xlogXactPrepare, 7, 1, 0), true, never},
		{"xid, a higher one", RecoveryStop{XidSet: true, Xid: 7, Inclusive: true}, xact(xlogXactCommit, 8, 1, 0), true, never},
		{"immediate, consistent before", RecoveryStop{Immediate: true}, xact(xlogXactCommit, 8, 1, 0), true, before},
	} {
		got := never
		if _, hit := c.stop.StopsBefore(c.rec, c.consistent); hit {
			got = before
		} else if _, hit := c.stop.StopsAfter(c.rec, c.consistent); hit {
			got = after
		}
		if got != c.want {
			t.Errorf("%s: stops %q, want %q", c.name, got, c.want)
		}
	}
	at := StopEval{Kind: StopAtTime, Time: 0}.Result().StopReason()
	if !strings.HasPrefix(at, "before ") || !strings.HasSuffix(at, "\n") {
		t.Errorf("reason for a time: %q", at)
	}
}
