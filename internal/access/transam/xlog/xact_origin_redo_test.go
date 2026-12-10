package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// TestXactRecordsCarryOriginForRedo pins M0149-0056d against PG 18.3's
// ParseCommitRecord / ParseAbortRecord / PrepareRedoAdd: every record that
// finishes or prepares an apply worker's transaction names the replication
// origin (XLR_BLOCK_ID_ORIGIN) and carries the remote position redo moves
// the origin to — xl_xact_origin after xl_xact_twophase (and the GID) for
// commit / abort records, the header's origin_lsn for a prepare.
func TestXactRecordsCarryOriginForRedo(t *testing.T) {
	origin := transam.TxnOrigin{ID: 9, LSN: 0x1783310, Time: 12345}
	decode := func(framed []byte) *XLogDecodedRecord {
		t.Helper()
		record, _, err := encodeRecordXLog(framed, 0)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := decodeRecordXLogDetailed(record)
		if err != nil {
			t.Fatal(err)
		}
		return dec.XLog
	}
	subs := []storage.TransactionID{11, 12}
	for _, tc := range []struct {
		name   string
		encode func(o transam.TxnOrigin) ([]byte, error)
	}{
		{"commit", func(o transam.TxnOrigin) ([]byte, error) {
			return EncodeXactCommitPGWithOriginAt(1, 10, subs, nil, nil, true, o)
		}},
		{"commit prepared", func(o transam.TxnOrigin) ([]byte, error) {
			return EncodeXactCommitPreparedPGWithOriginAt(1, 10, subs, nil, true, o)
		}},
		{"abort prepared", func(o transam.TxnOrigin) ([]byte, error) {
			return EncodeXactAbortPreparedPGWithOriginAt(1, 10, subs, nil, o)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			framed, err := tc.encode(origin)
			if err != nil {
				t.Fatal(err)
			}
			rec := decode(framed)
			if rec.RecordOrigin != origin.ID {
				t.Fatalf("record origin = %d, want %d", rec.RecordOrigin, origin.ID)
			}
			p, err := ParseXactRecord(rec.Header.Info, rec.MainData)
			if err != nil {
				t.Fatal(err)
			}
			if !p.HasOrigin || p.OriginLSN != origin.LSN || p.OriginTimestamp != origin.Time {
				t.Errorf("origin = {%v %#x %d}, want {true %#x %d}", p.HasOrigin, p.OriginLSN, p.OriginTimestamp, origin.LSN, origin.Time)
			}
			if len(p.Subxacts) != 2 {
				t.Errorf("subxacts = %v, want 2", p.Subxacts)
			}
			// No origin: no origin block, no HAS_ORIGIN.
			framed, err = tc.encode(transam.TxnOrigin{})
			if err != nil {
				t.Fatal(err)
			}
			rec = decode(framed)
			p, err = ParseXactRecord(rec.Header.Info, rec.MainData)
			if err != nil {
				t.Fatal(err)
			}
			if rec.RecordOrigin != 0 || p.HasOrigin || p.OriginLSN != 0 {
				t.Errorf("local record: origin %d, parsed %+v", rec.RecordOrigin, p)
			}
		})
	}

	// A commit record with XACT_XINFO_HAS_GID: the origin follows the
	// NUL-terminated GID (ParseCommitRecord).
	t.Run("gid before origin", func(t *testing.T) {
		md := []byte{1, 0, 0, 0, 0, 0, 0, 0} // xact_time
		xinfo := uint32(xactXinfoHasTwophase | xactXinfoHasGID | xactXinfoHasOrigin)
		md = append(md, byte(xinfo), byte(xinfo>>8), 0, 0)
		md = append(md, 10, 0, 0, 0) // xl_xact_twophase
		md = append(md, []byte("gx1\x00")...)
		md = append(md, 0x10, 0x33, 0x78, 0x01, 0, 0, 0, 0, 7, 0, 0, 0, 0, 0, 0, 0)
		p, err := ParseXactRecord(xlogXactCommitPrepared|xlogXactHasInfo, md)
		if err != nil {
			t.Fatal(err)
		}
		if p.TwophaseXid != 10 || !p.HasOrigin || p.OriginLSN != 0x1783310 || p.OriginTimestamp != 7 {
			t.Errorf("parsed %+v", p)
		}
	})

	t.Run("prepare", func(t *testing.T) {
		state := EncodeTwoPhaseState(TwoPhaseState{XID: 10, GID: "pg_gid_16394_755", Subxacts: subs, OriginLSN: origin.LSN, OriginTimestamp: origin.Time})
		framed, err := EncodeXactPreparePGWithOrigin(10, state, origin.ID)
		if err != nil {
			t.Fatal(err)
		}
		rec := decode(framed)
		if rec.RecordOrigin != origin.ID {
			t.Fatalf("record origin = %d, want %d", rec.RecordOrigin, origin.ID)
		}
		st, err := ParseTwoPhaseState(rec.MainData)
		if err != nil {
			t.Fatal(err)
		}
		if st.OriginLSN != origin.LSN || st.OriginTimestamp != origin.Time || st.GID != "pg_gid_16394_755" {
			t.Errorf("state = %+v", st)
		}
		framed, err = EncodeXactPreparePG(10, state)
		if err != nil {
			t.Fatal(err)
		}
		if rec := decode(framed); rec.RecordOrigin != 0 {
			t.Errorf("local prepare names origin %d", rec.RecordOrigin)
		}
	})
}
