package executor

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// TestApplyWorkerFollowsLocalDDL pins M0149-0080c against PG 18.3's
// logicalrep_rel_open (relation.c): a local relation change invalidates
// the relation map entry (logicalrep_relmap_invalidate_cb), and the next
// change finds the local table by name again and rebuilds the column map,
// with no new Relation message. goopg kept both until the next Relation
// message. After a local DROP COLUMN the apply goroutine indexed past the
// row, which took the server down (001_rep_changes.pl); DROP + ADD keeps
// the column count, and a re-created table is a different one.
func TestApplyWorkerFollowsLocalDDL(t *testing.T) {
	const remoteOID = 777
	relMsg := &xlog.DecodedMessage{Kind: 'R', Relation: &xlog.DecodedRelation{
		OID: remoteOID, Schema: "public", Name: "m",
		Columns: []xlog.DecodedAttr{{Name: "a", TypeOID: 23, Flags: 1}, {Name: "c", TypeOID: 25}},
	}}
	col := func(v string) xlog.DecodedColumn { return xlog.DecodedColumn{Status: 't', Bytes: []byte(v)} }
	ins := func(a, c string) *xlog.DecodedMessage {
		return &xlog.DecodedMessage{Kind: 'I', RelOID: remoteOID, NewTuple: []xlog.DecodedColumn{col(a), col(c)}}
	}
	text := func(name string) catalog.Column { return catalog.Column{Name: name, Type: catalog.Type{Name: "text"}} }
	reorder := func(tbl *catalog.Table, cols ...catalog.Column) {
		for i := range cols {
			cols[i].Ordinal = i
		}
		tbl.Columns = cols
	}
	intA := catalog.Column{Name: "a", Type: catalog.Type{Name: "int4"}}

	for _, tc := range []struct {
		name string
		ddl  func(t *testing.T, im *catalog.InMemory, tbl *catalog.Table)
		want string // the row applied after the DDL, as name=value
	}{
		{"drop-column", func(_ *testing.T, _ *catalog.InMemory, tbl *catalog.Table) {
			reorder(tbl, text("c"), intA) // d dropped
		}, "a=2,c=two"},
		{"drop-then-add-same-length", func(_ *testing.T, _ *catalog.InMemory, tbl *catalog.Table) {
			reorder(tbl, text("c"), intA, text("e")) // d dropped, e added
		}, "a=2,c=two,e=<null>"},
		{"table-recreated", func(t *testing.T, im *catalog.InMemory, _ *catalog.Table) {
			if err := im.DropTable(parser.ObjectName{Schema: "public", Name: "m"}); err != nil {
				t.Fatal(err)
			}
			if _, err := im.CreateTable(parser.ObjectName{Schema: "public", Name: "m"}, []catalog.Column{intA, text("c")}); err != nil {
				t.Fatal(err)
			}
		}, "a=2,c=two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cat, cleanup := newStorageFixture(t)
			defer cleanup()
			im := cat.(*catalog.InMemory)
			tbl, err := im.CreateTable(parser.ObjectName{Schema: "public", Name: "m"}, []catalog.Column{text("d"), text("c"), intA})
			if err != nil {
				t.Fatal(err)
			}
			w := NewApplyWorker(cat, ctx.Pool, ctx.TxnMgr)
			defer w.SafeRollback()
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("apply panicked (this stops the server): %v", p)
				}
			}()
			apply := func(xid uint32, lsn uint64, msgs ...*xlog.DecodedMessage) {
				t.Helper()
				all := append([]*xlog.DecodedMessage{{Kind: 'B', XID: storage.TransactionID(xid), CommitLSN: lsn}}, msgs...)
				all = append(all, &xlog.DecodedMessage{Kind: 'C', CommitLSN: lsn, EndLSN: lsn})
				for _, m := range all {
					if _, err := w.ApplyMessage(m); err != nil {
						t.Fatalf("%c: %v", m.Kind, err)
					}
				}
			}
			apply(100, 0x100, relMsg, ins("1", "one"))
			// The DDL here does not rewrite the row, so it must be gone.
			apply(102, 0x180, &xlog.DecodedMessage{Kind: 'D', RelOID: remoteOID, OldTuple: []xlog.DecodedColumn{col("1"), col("one")}})
			tc.ddl(t, im, tbl)
			apply(101, 0x200, ins("2", "two")) // no new Relation message

			now, ok := cat.LookupTable(parser.ObjectName{Schema: "public", Name: "m"})
			if !ok {
				t.Fatal("m not found")
			}
			tx, _ := ctx.TxnMgr.Begin(0)
			defer ctx.TxnMgr.Rollback(tx)
			rc := NewContext()
			rc.Pool, rc.Catalog, rc.TxnMgr, rc.Tx = ctx.Pool, cat, ctx.TxnMgr, tx
			rc.Snap, _ = ctx.TxnMgr.SnapshotFor(tx)
			key := make(Row, len(now.Columns))
			for i, c := range now.Columns {
				key[i] = NullDatum
				if c.Name == "a" {
					key[i] = NewIntDatum(2)
				}
			}
			found, err := applyFindTuple(rc, cat.RelFileNode(now), now, now.Columns, key, nil)
			if err != nil || found == nil {
				t.Fatalf("row a=2 is not in the current table m (found %v, err %v)", found, err)
			}
			var got []string
			for i, c := range now.Columns {
				v := "<null>"
				if !found.row[i].IsNull() {
					v = detailValueText(nil, c.Type, found.row[i])
				}
				got = append(got, fmt.Sprintf("%s=%s", c.Name, v))
			}
			sort.Strings(got)
			if s := strings.Join(got, ","); s != tc.want {
				t.Errorf("row = %s, want %s", s, tc.want)
			}
		})
	}
}
