package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/misc"
)

func TestDeclaredParamType(t *testing.T) {
	for spelled, want := range map[string]catalog.Type{
		"integer":                     {Name: "integer"},
		"varchar(10)":                 {Name: "varchar"},
		"timestamp(3) with time zone": {Name: "timestamp with time zone"},
		"text[5]":                     {Name: "text", IsArray: true},
		"int4[][]":                    {Name: "int4", IsArray: true},
		"char":                        {Name: "bpchar"},
		"char(3)":                     {Name: "bpchar"},
		`"char"`:                      {Name: "char"},
		`"Mood"[]`:                    {Name: "Mood", IsArray: true},
	} {
		got := declaredParamType(spelled)
		if got.Name != want.Name || got.IsArray != want.IsArray {
			t.Errorf("declaredParamType(%q) = %+v, want %+v", spelled, got, want)
		}
	}
	if got := declaredParamTypes([]string{"unknown", "int4"}); got[0].Name != "" || got[1].Name != "int4" {
		t.Errorf("declaredParamTypes: unknown must stay undeclared: %+v", got)
	}
}

func TestTypeFromOID(t *testing.T) {
	cat := catalog.NewInMemory()
	for oid, want := range map[uint32]string{
		23: "int4", 25: "text", 1042: "bpchar", 18: "char", 1007: "int4[]", 1015: "varchar[]", 3904: "int4range",
	} {
		got, ok := typeFromOID(cat, oid)
		name := got.Name
		if got.IsArray {
			name += "[]"
		}
		if !ok || name != want {
			t.Errorf("typeFromOID(%d) = %q %v, want %q", oid, name, ok, want)
		}
	}
	for _, oid := range []uint32{0, 705, 999999} {
		if got, ok := typeFromOID(cat, oid); ok {
			t.Errorf("typeFromOID(%d) = %+v, want none", oid, got)
		}
	}
}

// TestPlanCacheKeyHoldsParamTypes: a plan records its parameters' types, so
// one statement text declared with two type lists needs two entries, and a
// statement without declared types keeps sharing the simple protocol's.
func TestPlanCacheKeyHoldsParamTypes(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.NewRegistry())
	key := func(types ...catalog.Type) string {
		return planCacheKey("SELECT $1", 5, extendedPlanFingerprint(sess, types))
	}
	text, bpchar := catalog.Type{Name: "text"}, catalog.Type{Name: "bpchar"}
	keys := map[string]string{
		"none": key(), "text": key(text), "bpchar": key(bpchar),
		"text[]": key(catalog.Type{Name: "text", IsArray: true}), "-,text": key(catalog.Type{}, text),
	}
	seen := map[string]string{}
	for name, k := range keys {
		if other, dup := seen[k]; dup {
			t.Errorf("types %s and %s share a cache key", name, other)
		}
		seen[k] = name
	}
	if keys["none"] != planCacheKey("SELECT $1", 5, sessionPlannerFingerprint(sess)) {
		t.Errorf("a statement without declared types must keep the session's key")
	}
}

// TestDeclaredParamTypeReachesPlanner: `($1).label` resolves only when the
// planner knows $1's composite type (transformIndirection), from PREPARE's
// list or from the Parse message's OIDs.
func TestDeclaredParamTypeReachesPlanner(t *testing.T) {
	addr, cat, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	r := extendedReader(t, conn)

	value := func(frames []libpq.Frame) string {
		t.Helper()
		if hasError(frames) {
			t.Fatalf("unexpected error: %+v", frames)
		}
		for _, f := range frames {
			if f.Type == libpq.MsgDataRow {
				return dataRowColumns(t, f.Payload)[0]
			}
		}
		t.Fatal("no row")
		return ""
	}
	if f := simpleStmt(t, conn, r, `CREATE TYPE lab AS (id int4, label text)`); hasError(f) {
		t.Fatalf("CREATE TYPE: %+v", f)
	}
	if f := simpleStmt(t, conn, r, `PREPARE p(lab) AS SELECT ($1).label`); hasError(f) {
		t.Fatalf("PREPARE: %+v", f)
	}
	if got := value(simpleStmt(t, conn, r, `EXECUTE p('(1,x)')`)); got != "x" {
		t.Errorf("EXECUTE: got %q, want x", got)
	}
	// The types belong to the EXECUTE alone.
	if f := simpleStmt(t, conn, r, `PREPARE q AS SELECT ($1).label`); hasError(f) {
		t.Fatalf("PREPARE q: %+v", f)
	}
	if f := simpleStmt(t, conn, r, `EXECUTE q('(1,x)')`); !hasError(f) {
		t.Errorf("EXECUTE q: $1 is untyped, want an error")
	}

	ct := cat.(*catalog.InMemory).LookupCompositeType("lab")
	if ct == nil {
		t.Fatal("type lab is not in the catalog")
	}
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", "SELECT ($1).label", []uint32{ct.OID}))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", nil, []bindParam{{value: "(1,y)"}}, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	if got := value(drainToReady(t, r)); got != "y" {
		t.Errorf("extended: got %q, want y", got)
	}
}
