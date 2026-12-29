package xlog

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// M0131-S25 — the index-AM boundary.
//
// rmids 12 (hash), 13 (gin), 14 (gist), 16 (spgist) and 17 (brin) are the five
// PG resource managers goopg has no redo for and — unlike the four S23 closed —
// cannot fake. This file guards the two things that CAN be right about a
// refusal:
//
//   - it names the access method, opcode, LSN and relation, instead of
//     "unsupported xlog record rmid=13"; and
//   - redo ends with it, however often the start is repeated.
//
// Design: docs/design/0131-0015-*.md §S25. Rationale for refusing rather than
// attempting an FPI-only replay is in index_am_refusal.go's header comment
// (GiST's NSN is not in the image; REGBUF_WILL_INIT blocks carry no image).

// decodeTestIndexAMRecord builds a structurally valid PG record under rmid/info
// and returns it in the shape the reader hands to replay: XLog populated,
// LSNs set. ApplyRecord only routes to the decoded dispatcher when r.XLog is
// non-nil, so a hand-built record without it would silently take the native
// payload[0] path and prove nothing.
func decodeTestIndexAMRecord(t *testing.T, rmid Rmgr, info byte, start, end uint64) Record {
	t.Helper()
	raw := encodeTestPGRecordRmid(t, rmid, info, []byte{9})
	decoded, err := decodeRecordXLogDetailed(raw)
	if err != nil {
		t.Fatalf("rmid=%d: decode err = %v, want nil", rmid, err)
	}
	return Record{StartLSN: start, EndLSN: end, XLog: decoded.XLog}
}

// TestIndexAMRefusalNamesAccessMethodAndLSN is the headline guard: the refusal
// message must be actionable. Every one of the five says the access method by
// the name a user typed in `USING <am>`, its rmid, its opcode and the LSN span
// — and stays fail-closed (error, applied=false, ErrUnsupportedRecord).
func TestIndexAMRefusalNamesAccessMethodAndLSN(t *testing.T) {
	cases := []struct {
		rmid Rmgr
		info byte
		am   string
	}{
		{RmgrHash, 0x20, "hash"},     // XLOG_HASH_INSERT
		{RmgrGin, 0x20, "gin"},       // XLOG_GIN_INSERT
		{RmgrGist, 0x30, "gist"},     // XLOG_GIST_PAGE_SPLIT
		{RmgrSPGist, 0x10, "spgist"}, // SPGIST_ADD_LEAF
		{RmgrBrin, 0x20, "brin"},     // XLOG_BRIN_UPDATE
	}
	for _, tc := range cases {
		r := decodeTestIndexAMRecord(t, tc.rmid, tc.info, 4200, 4300)
		// The arm refuses before touching storage, so a nil manager keeps this
		// a pure unit test.
		applied, err := replayDecodedXLogRecord(nil, r)
		if err == nil {
			t.Fatalf("%s: replay err = nil (applied=%v), want refusal", tc.am, applied)
		}
		if applied {
			t.Fatalf("%s: applied = true alongside error", tc.am)
		}
		if !errors.Is(err, ErrUnsupportedRecord) {
			t.Fatalf("%s: err = %v, want ErrUnsupportedRecord", tc.am, err)
		}
		msg := err.Error()
		for _, want := range []string{
			tc.am,
			"rmid=" + strconv.Itoa(int(tc.rmid)),
			fmt.Sprintf("opcode=0x%02x", tc.info),
			"lsn[4200,4300]",
			"REINDEX",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("%s: err = %q, want it to contain %q", tc.am, msg, want)
			}
		}
	}
}

// TestIndexAMRefusalMasksBrinInitPageFlag covers the one per-AM detail that is
// easy to get wrong: XLOG_BRIN_INIT_PAGE (0x80, brin_xlog.h:43) is a FLAG ORed
// onto the opcode, masked off with XLOG_BRIN_OPMASK (0x70, brin_xlog.h:38)
// before brin_redo's switch. Reporting 0xa0 would name an opcode that does not
// exist in brin_xlog.h and send the reader hunting for it.
func TestIndexAMRefusalMasksBrinInitPageFlag(t *testing.T) {
	// XLOG_BRIN_UPDATE (0x20) | XLOG_BRIN_INIT_PAGE (0x80).
	r := decodeTestIndexAMRecord(t, RmgrBrin, 0xA0, 10, 20)
	_, err := replayDecodedXLogRecord(nil, r)
	if err == nil {
		t.Fatal("replay err = nil, want refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, "opcode=0x20") {
		t.Fatalf("err = %q, want the OPMASK-ed opcode 0x20", msg)
	}
	if strings.Contains(msg, "opcode=0xa0") {
		t.Fatalf("err = %q, reports the init-page flag as part of the opcode", msg)
	}
	if !strings.Contains(msg, "init_page") {
		t.Fatalf("err = %q, want the init-page flag reported separately", msg)
	}
}

// TestIndexAMRefusalStopsRedo: redo ends with the error at the record. What
// was applied before it stays, as after a crash in recovery: the redo point is
// the same for the next start, of goopg or of PostgreSQL, and pages that are
// newer than a record are not changed again.
func TestIndexAMRefusalStopsRedo(t *testing.T) {
	heapRaw, _, _ := encodeTestPGHeapInsertRecord(t)
	heapDecoded, err := decodeRecordXLogDetailed(heapRaw)
	if err != nil {
		t.Fatal(err)
	}
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir()})
	defer mgr.Close()
	records := []Record{
		{StartLSN: 1, EndLSN: 2, XLog: heapDecoded.XLog},
		decodeTestIndexAMRecord(t, RmgrGin, 0x20, 3, 4),
	}
	for range 2 {
		stats, err := ReplayRecords(mgr, records)
		if !errors.Is(err, ErrUnsupportedRecord) || !strings.Contains(err.Error(), "gin") {
			t.Fatalf("err = %v, want the refusal of gin", err)
		}
		if stats.Applied != 1 {
			t.Fatalf("stats.Applied = %d, want the record before the refused one", stats.Applied)
		}
	}
}
