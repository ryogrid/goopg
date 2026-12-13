package replication

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// TestSQLChangesEmptyTransaction covers pgoutput's empty-transaction rule as
// pg_logical_slot_get_binary_changes sees it: a transaction that publishes
// nothing yields no rows. A BEGIN row carries the LSN of the change that
// caused it (change_cb_wrapper and message_cb_wrapper set write_location),
// and a non-transactional message has xid 0 and no BEGIN. M0149-0051,
// M0149-0080i.
func TestSQLChangesEmptyTransaction(t *testing.T) {
	col := &sqlChangeCollector{}
	pg := xlog.NewPgOutput(&xlog.CatalogSnapshot{}, col)
	pg.SetMessages(true)
	p := &sqlChangePlugin{pg: pg, col: col}
	for i, err := range []error{
		p.Begin(700, 20), p.Commit(700, 20),
		p.LogicalMessage(0, 30, false, "p", []byte("x")),
		p.Begin(701, 60), p.LogicalMessage(701, 50, true, "p", []byte("x")), p.Commit(701, 60),
		p.Begin(702, 80), // no change before decoding ends
	} {
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	got := ""
	for _, r := range col.rows {
		got += fmt.Sprintf("%c lsn=%d xid=%d; ", r.Data[0], r.LSN, r.XID)
	}
	if want := "M lsn=30 xid=0; B lsn=50 xid=701; M lsn=50 xid=701; C lsn=60 xid=701; "; got != want {
		t.Errorf("rows = %s\nwant   %s", got, want)
	}
}
