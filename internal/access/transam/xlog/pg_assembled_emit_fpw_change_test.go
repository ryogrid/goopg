package xlog

import "testing"

// TestEncodeXLogFPWChangePGLayout pins XLOG_FPW_CHANGE to PG's layout:
// UpdateFullPageWrites (xlog.c) registers the bool as main data, so the
// record is the 24-byte header + XLR_BLOCK_ID_DATA_SHORT + length 1 + the
// byte = xl_tot_len 27, and the main data decodes back to the flag.
// M0149-0029d: the encoder framed the bare byte (xl_tot_len 25); a standby
// restored from a base backup of a full_page_writes=off goopg primary
// stopped replay at that record.
func TestEncodeXLogFPWChangePGLayout(t *testing.T) {
	for _, fpw := range []bool{false, true} {
		payload, err := EncodeXLogFPWChangePG(fpw)
		if err != nil {
			t.Fatal(err)
		}
		rmid, info, xid, body, ok := unframePGAssembled(payload)
		if !ok || rmid != RmgrXLog || info != xlogXLogFPWChange || xid != 0 {
			t.Fatalf("fpw=%v: envelope rmid=%v info=%#x xid=%d ok=%v", fpw, rmid, info, xid, ok)
		}
		want := byte(0)
		if fpw {
			want = 1
		}
		if len(body) != 3 || body[0] != 0xFF || body[1] != 1 || body[2] != want {
			t.Fatalf("fpw=%v: assembled body = % x, want ff 01 %02x", fpw, body, want)
		}
		stream, totLen, err := encodeAssembledXLog(body, rmid, info, xid, 0)
		if err != nil {
			t.Fatal(err)
		}
		if totLen != 27 {
			t.Fatalf("fpw=%v: xl_tot_len = %d, want 27", fpw, totLen)
		}
		hdr, err := DecodeXLogRecordHeader(stream)
		if err != nil {
			t.Fatalf("fpw=%v: header: %v", fpw, err)
		}
		if hdr.TotLen != 27 {
			t.Fatalf("fpw=%v: decoded xl_tot_len = %d, want 27", fpw, hdr.TotLen)
		}
	}
}
