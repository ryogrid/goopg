package executor

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestHeapTupleUpdateStatus has the answers of HeapTupleSatisfiesUpdate for the
// states a tuple can be in, as command 5 of an open transaction sees them.
func TestHeapTupleUpdateStatus(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	begin := func(end func(transam.Transaction) error) storage.TransactionID {
		t.Helper()
		tx, err := ctx.TxnMgr.Begin(transam.IsolationReadCommitted)
		if err != nil {
			t.Fatal(err)
		}
		xid, err := ctx.TxnMgr.AssignXID(tx)
		if err != nil {
			t.Fatal(err)
		}
		if end != nil {
			tx.XID = xid
			if err := end(tx); err != nil {
				t.Fatal(err)
			}
		}
		return xid
	}
	old := begin(ctx.TxnMgr.Commit)
	committed, aborted, open := begin(ctx.TxnMgr.Commit), begin(ctx.TxnMgr.Rollback), begin(nil)
	if err := ctx.MaterializeWriterXID(); err != nil {
		t.Fatal(err)
	}
	own := ctx.Tx.XID
	ctx.CmdID = 5
	ctx.MultiXact = multixact.NewStore()
	multi := func(updater storage.TransactionID) storage.TransactionID {
		id, err := ctx.MultiXact.CreateFromMembers([]multixact.Member{{Xid: open, Status: multixact.StatusForKeyShare}, {Xid: updater, Status: multixact.StatusNoKeyUpdate}})
		if err != nil {
			t.Fatal(err)
		}
		return storage.TransactionID(id)
	}
	combo := func(cmin, cmax storage.CommandId) storage.CommandId {
		h := storage.HeapTupleHeader{Xmin: own, Xvac: storage.TransactionID(cmin)}
		transam.AdjustCmax(&h, cmax, ctx.comboStore())
		return h.GetRawCommandId()
	}

	self, next := storage.ItemPointer{Block: 3, Offset: 1}, storage.ItemPointer{Block: 3, Offset: 2}
	for _, c := range []struct {
		name       string
		xmin, xmax storage.TransactionID
		cid        storage.CommandId
		mask       uint16
		ctid       storage.ItemPointer
		want       tmResult
		wantXmax   storage.TransactionID
	}{
		{"live", old, 0, 0, 0, self, tmOK, 0},
		{"xmax set but invalid", old, committed, 0, storage.HeapXmaxInvalid, next, tmOK, 0},
		{"inserted by an earlier command", own, 0, 4, 0, self, tmOK, 0},
		{"inserted by this command", own, 0, 5, 0, self, tmInvisible, 0},
		{"inserted by a later command", own, 0, 6, 0, self, tmInvisible, 0},
		{"inserted by this command and locked", own, own, 5, storage.HeapXmaxLockOnly | storage.HeapXmaxExclLock, self, tmInvisible, 0},
		{"locked by an open transaction", old, open, 0, storage.HeapXmaxLockOnly | storage.HeapXmaxExclLock, self, tmOK, 0},
		{"changed by an earlier command", old, own, 4, 0, next, tmInvisible, own},
		{"changed by this command", old, own, 5, 0, next, tmSelfModified, own},
		{"changed by a later command", old, own, 6, 0, next, tmSelfModified, own},
		{"deleted by this command", old, own, 5, 0, self, tmSelfModified, own},
		{"own row changed by this command", own, own, combo(2, 5), storage.HeapComboCID, next, tmSelfModified, own},
		{"own row changed by an earlier command", own, own, combo(2, 4), storage.HeapComboCID, next, tmInvisible, own},
		{"being updated", old, open, 0, 0, next, tmBeingModified, open},
		{"update rolled back", old, aborted, 0, 0, next, tmOK, 0},
		{"updated", old, committed, 0, 0, next, tmUpdated, committed},
		{"deleted", old, committed, 0, 0, self, tmDeleted, committed},
		{"updated, with a locker", old, multi(committed), 0, storage.HeapXmaxIsMulti, next, tmUpdated, committed},
		{"update rolled back, with a locker", old, multi(aborted), 0, storage.HeapXmaxIsMulti, next, tmOK, 0},
		{"updated by this command, with a locker", old, multi(own), 5, storage.HeapXmaxIsMulti, next, tmSelfModified, own},
	} {
		h := storage.HeapTupleHeader{Xmin: c.xmin, Xmax: c.xmax, Xvac: storage.TransactionID(c.cid), Infomask: c.mask, CTID: c.ctid}
		got, f := ctx.heapTupleUpdateStatus(&h, self)
		if got != c.want || f.xmax != c.wantXmax {
			t.Errorf("%s: status %d xmax %d, want %d and %d", c.name, got, f.xmax, c.want, c.wantXmax)
		}
	}
}

// TestRowTargetSettle follows the row from the version that an old snapshot saw to
// its newest one, on the same page and off it, although the snapshot sees none of
// the later versions. Before, a version that was committed after the snapshot
// could count as "row gone", and the change was lost.
func TestRowTargetSettle(t *testing.T) {
	for _, c := range []struct {
		name    string
		level   transam.IsolationLevel
		changes []string
		want    tmResult
		row     string
		code    string
	}{
		{"unchanged", transam.IsolationReadCommitted, nil, tmOK, "", ""},
		{"HOT", transam.IsolationReadCommitted, []string{"UPDATE it SET b = 'x'", "UPDATE it SET b = 'y'"}, tmOK, "1y", ""},
		{"key", transam.IsolationReadCommitted, []string{"UPDATE it SET a = 2", "UPDATE it SET b = 'y'", "UPDATE it SET a = 3"}, tmOK, "3y", ""},
		{"deleted at the end", transam.IsolationReadCommitted, []string{"UPDATE it SET a = 2", "DELETE FROM it"}, tmDeleted, "", ""},
		{"updated, REPEATABLE READ", transam.IsolationRepeatableRead, []string{"UPDATE it SET b = 'x'"}, 0, "", "40001"},
		{"deleted, REPEATABLE READ", transam.IsolationRepeatableRead, []string{"DELETE FROM it"}, 0, "", "40001"},
		{"other partition", transam.IsolationReadCommitted, []string{"UPDATE pt SET a = 2"}, 0, "", "40001"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cat, cleanup := newDDLFixture(t)
			defer cleanup()
			next := func(level transam.IsolationLevel) {
				t.Helper()
				err := ctx.TxnMgr.Commit(ctx.Tx)
				if err == nil {
					ctx.Tx, err = ctx.TxnMgr.Begin(level)
				}
				if err == nil {
					ctx.Snap, err = ctx.TxnMgr.SnapshotFor(ctx.Tx)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			run := func(sql string) {
				t.Helper()
				if err := runDDL(t, ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			run("CREATE TABLE it (a int PRIMARY KEY, b text)")
			run("INSERT INTO it VALUES (1, 'a')")
			run("CREATE TABLE pt (a int, b text) PARTITION BY LIST (a)")
			run("CREATE TABLE pt1 PARTITION OF pt FOR VALUES IN (1)")
			run("CREATE TABLE pt2 PARTITION OF pt FOR VALUES IN (2)")
			run("INSERT INTO pt VALUES (1, 'a')")
			next(transam.IsolationReadCommitted)
			old := ctx.Snap.Clone()
			for _, sql := range c.changes {
				run(sql)
				next(c.level)
			}
			ctx.Snap = old
			name := "it"
			if c.name == "other partition" {
				name = "pt1"
			}
			tbl, _ := cat.LookupTable(parser.ObjectName{Name: name})
			target := &rowTarget{ctx: ctx, rel: cat.RelFileNode(tbl), cols: tbl.Columns, ptr: storage.ItemPointer{Offset: 1}, req: multixact.StatusUpdate}
			st, _, row, err := target.settle()
			var ee *ExecError
			if c.code != "" {
				if !errors.As(err, &ee) || ee.Code != c.code {
					t.Fatalf("err = %v, want %s", err, c.code)
				}
				return
			}
			got := ""
			for _, d := range row {
				got += d.Format()
			}
			if err != nil || st != c.want || got != c.row {
				t.Errorf("status %d row %q err %v, want %d %q", st, got, err, c.want, c.row)
			}
		})
	}
}

// An update that is not HOT marks the old version first and writes its t_ctid
// later. Whoever looks at the row while that and the commit happen must not take
// it for deleted: the change of a waiting UPDATE was lost.
func TestRowTargetSettleDuringUpdate(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	for _, sql := range []string{"CREATE TABLE it (a int)", "INSERT INTO it VALUES (1), (2)"} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := ctx.TxnMgr.Commit(ctx.Tx); err != nil {
		t.Fatal(err)
	}
	tbl, _ := cat.LookupTable(parser.ObjectName{Name: "it"})
	rel := cat.RelFileNode(tbl)
	old, next := storage.ItemPointer{Offset: 1}, storage.ItemPointer{Offset: 2}
	s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel})
	if err != nil {
		t.Fatal(err)
	}
	defer ctx.Pool.Unpin(s)
	change := func(fn func(page storage.Page) error) {
		s.Lock()
		defer s.Unlock()
		if err := fn(s.Page()); err != nil {
			t.Error(err)
		}
	}
	for range 60000 {
		updater, err := ctx.TxnMgr.Begin(transam.IsolationReadCommitted)
		if err != nil {
			t.Fatal(err)
		}
		if updater.XID, err = ctx.TxnMgr.AssignXID(updater); err != nil {
			t.Fatal(err)
		}
		if ctx.Tx, err = ctx.TxnMgr.Begin(transam.IsolationReadCommitted); err != nil {
			t.Fatal(err)
		}
		// The new version is there before, which nobody can see.
		change(func(page storage.Page) error {
			raw, err := storage.PageGetItemRawNoCopy(page, next.Offset)
			if err != nil {
				return err
			}
			binary.LittleEndian.PutUint32(raw, uint32(updater.XID))
			if err := storage.PageSetHeapTupleCtid(page, old.Offset, old); err != nil {
				return err
			}
			return storage.PageSetHeapTupleXmax(page, old.Offset, updater.XID)
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := stampOldCtid(ctx, rel, old.Block, old.Offset, next); err != nil {
				t.Error(err)
			}
			if err := ctx.TxnMgr.Commit(updater); err != nil {
				t.Error(err)
			}
		}()
		target := &rowTarget{ctx: ctx, rel: rel, cols: tbl.Columns, ptr: old, req: multixact.StatusUpdate}
		st, _, _, err := target.settle()
		<-done
		if err != nil || st != tmOK || target.ptr != next {
			t.Fatalf("status %d at %v, err %v; want the new version %v", st, target.ptr, err, next)
		}
		if err := ctx.TxnMgr.Commit(ctx.Tx); err != nil {
			t.Fatal(err)
		}
	}
}
