package postgresfdw

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
)

// The error of a FETCH must not get lost if the node that has read its result
// drops it: the remote transaction has failed.
func TestPendingFetchKeepsError(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	s.XactCallbacks.Begin()
	c := s.connect(um)
	scan := &scanState{ctx: s.Context, conn: c, scan: &optimizer.ForeignScan{Table: &catalog.Table{}},
		priv: &scanPrivate{sql: "SELECT 1 / (g - 1) FROM generate_series(1, 2) g", fetchSize: 100}}
	scan.cursor.number = c.GetCursorNumber()
	scan.SetAsync()
	if err := scan.fetchBegin(); err != nil {
		t.Fatal(err)
	}
	if !scan.fetching() {
		t.Fatal("no request")
	}
	_, first := c.ExecQuery(s.Context, "SELECT 1")
	if ee, ok := first.(*executor.ExecError); !ok || ee.Code != "22012" {
		t.Fatalf("ExecQuery = %v", first)
	}
	if _, err := c.ExecQuery(s.Context, "SELECT 1"); err != first {
		t.Errorf("the second ExecQuery = %v", err)
	}
	if err := scan.End(); err != first {
		t.Errorf("End = %v", err)
	}
	s.XactCallbacks.Abort()
	if c.PendingAreq != nil {
		t.Error("the request outlived the transaction")
	}
}
