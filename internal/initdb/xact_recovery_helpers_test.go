package initdb

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/storage"
)

// redoXacts applies the transaction part of all records in walDir.
func redoXacts(walDir string, clog *transam.CLog, txnMgr *transam.Manager) (*xactRedo, error) {
	x := &xactRedo{clog: clog, txnMgr: txnMgr, twoPhase: &twoPhaseRedo{found: map[storage.TransactionID]*pendingPrepared{}}}
	records, err := xlog.ReadAll(walDir, 0)
	if err != nil {
		return nil, err
	}
	start, _ := xlog.ExportedReplayStart(records)
	for _, r := range records[start:] {
		if err := x.record(r); err != nil {
			return nil, err
		}
	}
	return x, nil
}

func replayCLogFromWAL(walDir string, clog *transam.CLog, txnMgr *transam.Manager) error {
	_, err := redoXacts(walDir, clog, txnMgr)
	return err
}

func replayNextOIDFromWAL(t *testing.T, walDir string) uint32 {
	t.Helper()
	x, err := redoXacts(walDir, newTestCLog(t), transam.NewManager())
	if err != nil {
		t.Fatal(err)
	}
	return x.nextOID
}

func newTestCLog(t *testing.T) *transam.CLog {
	t.Helper()
	clog, err := transam.OpenCLog(t.TempDir() + "/pg_xact")
	if err != nil {
		t.Fatal(err)
	}
	if err := clog.EnablePGSLRUMirror(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return clog
}
