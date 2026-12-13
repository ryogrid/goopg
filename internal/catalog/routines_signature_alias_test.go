package catalog

import "testing"

// TestRoutineSignatureKeysBuiltinAliasesAlike pins that a builtin argument
// type keys a routine the same way under every one of its names, as PG's
// proargtypes stores the type OID. 012_subtransactions' PG-primary pairing
// broke on this: the goopg standby replayed the PG primary's
// hs_subxids(integer) pg_proc row, which names types by OID ("int4",
// pgProcRowRoutine); after promotion CREATE OR REPLACE hs_subxids(integer)
// missed it and registered a second routine, and the next call failed with
// "function hs_subxids is not unique" (AI-20261209-094030-005, M0149-0123).
func TestRoutineSignatureKeysBuiltinAliasesAlike(t *testing.T) {
	// The replayed routine (OID from the PG primary), then CREATE OR REPLACE
	// with the parser's spelling.
	rs := NewRoutines()
	replayed := rs.CreateDuringRecovery(&Routine{
		OID: 16387, Name: "hs_subxids", Schema: "public", Language: "plpgsql",
		ArgTypes: []Type{{Name: "int4"}}, ArgNames: []string{""},
		ReturnType: Type{Name: "void"}, Body: "old",
	})
	got, err := rs.Create(&Routine{
		Name: "hs_subxids", Schema: "public", Language: "plpgsql",
		ArgTypes: []Type{{Name: "integer"}}, ArgNames: []string{"n"},
		ReturnType: Type{Name: "void"}, Body: "new",
	}, true)
	if err != nil {
		t.Fatalf("CREATE OR REPLACE: %v", err)
	}
	if got.OID != replayed.OID {
		t.Errorf("CREATE OR REPLACE made OID %d, want the replayed routine's %d", got.OID, replayed.OID)
	}
	n := 0
	for _, r := range rs.List() {
		if r.Name == "hs_subxids" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d hs_subxids routines registered, want 1", n)
	}

	// A plain duplicate CREATE under another alias is the same signature.
	rs2 := NewRoutines()
	if _, err := rs2.Create(&Routine{Name: "f", Language: "sql", ArgTypes: []Type{{Name: "double precision"}, {Name: "bigint[]"}}}, false); err != nil {
		t.Fatalf("CREATE f: %v", err)
	}
	if _, err := rs2.Create(&Routine{Name: "f", Language: "sql", ArgTypes: []Type{{Name: "float8"}, {Name: "int8[]"}}}, false); err == nil {
		t.Errorf("CREATE f(float8, int8[]) after f(double precision, bigint[]) succeeded; want ErrRoutineExists")
	}

	for _, c := range []struct{ in, want string }{
		{"integer", "int4"},
		{"INT", "int4"},
		{"character varying", "varchar"},
		{"boolean", "bool"},
		{"bigint[]", "int8[]"},
		{"text", "text"},
		{"MyType", "mytype"},     // a user type keeps its (lowercased) name
		{"mytype[]", "mytype[]"}, // and so does its array
		{"char", "char"},         // bpchar or "char": ambiguous, left alone
	} {
		if got := signatureTypeName(c.in); got != c.want {
			t.Errorf("signatureTypeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
