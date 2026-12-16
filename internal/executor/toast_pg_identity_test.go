package executor

import (
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestToastRelationUsesPGClassIdentity pins M0149-0029c slice 1: a table
// whose pg_class row names a real TOAST relation (a PG-origin table replayed
// onto a goopg standby: PGToastRelOID / PGToastRelFileNode) exposes that
// relation, not the synthetic parent OID + 100M one — reltoastrelid, the
// relkind 't' row's OID and relfilenode, the OID → name / parent / file
// lookups — and ToastRelFor stores and reads its chunks in that file. A table
// without one keeps the synthetic identity.
func TestToastRelationUsesPGClassIdentity(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	if err := runDDL(t, ctx, `CREATE TABLE pgorigin (id integer, data text)`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE TABLE local (id integer, data text)`); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "pgorigin"})
	if !ok {
		t.Fatal("table not found")
	}
	local, _ := cat.LookupTable(parser.ObjectName{Name: "local"})
	const toastOID, toastFile = uint32(16450), uint32(16460)
	tbl.PGToastRelOID, tbl.PGToastRelFileNode = toastOID, toastFile
	im := cat.(*catalog.InMemory)
	mainRel := im.RelFileNode(tbl)
	RegisterToastRelOverride(mainRel, tbl.ToastFileOID())
	defer RegisterToastRelOverride(mainRel, 0)

	pgClass, _ := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_class"})
	var reltoast, toastRowFile, localReltoast string
	for _, r := range pgClass.VirtualRows() {
		if len(r) <= 17 {
			continue
		}
		switch {
		case r[1] == "pgorigin":
			reltoast = r[13]
		case r[1] == "local":
			localReltoast = r[13]
		case r[0] == strconv.Itoa(int(toastOID)):
			toastRowFile = r[7]
			if r[17] != "t" || r[1] != "pg_toast_"+strconv.Itoa(int(tbl.OID)) {
				t.Errorf("TOAST row = (%s, relkind %s), want pg_toast_%d, t", r[1], r[17], tbl.OID)
			}
		}
	}
	if reltoast != strconv.Itoa(int(toastOID)) {
		t.Errorf("reltoastrelid = %q, want %d", reltoast, toastOID)
	}
	if toastRowFile != strconv.Itoa(int(toastFile)) {
		t.Errorf("TOAST row relfilenode = %q, want %d", toastRowFile, toastFile)
	}
	if want := strconv.Itoa(int(catalog.ToastRelOID(local.OID))); localReltoast != want {
		t.Errorf("local reltoastrelid = %q, want the synthetic %s", localReltoast, want)
	}
	if name, ok := im.ToastRelName(toastOID); !ok || name != "pg_toast.pg_toast_"+strconv.Itoa(int(tbl.OID)) {
		t.Errorf("ToastRelName = %q, %v", name, ok)
	}
	if p, ok := im.ToastParentTable(toastOID); !ok || p.OID != tbl.OID {
		t.Errorf("ToastParentTable = %v, %v", p, ok)
	}
	if rel, ok := im.ToastRelFileNodeByOID(toastOID); !ok || rel.RelOid != toastFile {
		t.Errorf("ToastRelFileNodeByOID = %+v, %v; want RelOid %d", rel, ok, toastFile)
	}
	if got := ToastRelFor(mainRel); got.RelOid != toastFile || got.DBOid != mainRel.DBOid {
		t.Errorf("ToastRelFor = %+v, want RelOid %d", got, toastFile)
	}
	if got := ToastRelFor(im.RelFileNode(local)); got.RelOid != local.OID+100_000_000 {
		t.Errorf("ToastRelFor(local) = %+v, want the synthetic file", got)
	}
}
