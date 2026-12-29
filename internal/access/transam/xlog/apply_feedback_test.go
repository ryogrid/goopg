package xlog

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
)

// The commit record of a remote_apply committer carries
// XACT_COMPLETION_APPLY_FEEDBACK (1 << 29), and no other does.
func TestCommitRecordAsksForApplyFeedback(t *testing.T) {
	for _, want := range []bool{false, true} {
		var opts []XactOption
		if want {
			opts = append(opts, XactApplyFeedback)
		}
		opts = append(opts, XactAELocks)
		plain, err := EncodeXactCommitPGWithOriginAt(1, 700, nil, nil, nil, false, transam.TxnOrigin{}, opts...)
		if err != nil {
			t.Fatal(err)
		}
		prep, err := EncodeXactCommitPreparedPGWithOriginAt(1, 700, nil, nil, false, transam.TxnOrigin{}, opts...)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range [][]byte{plain, prep} {
			raw, _, err := encodeRecordXLog(b, 0)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := decodeRecordXLogDetailed(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := wantsApplyFeedback(Record{XLog: rec.XLog}); got != want {
				t.Errorf("info %#x: apply feedback %v, want %v", rec.XLog.Header.Info, got, want)
			}
		}
	}
}
