package parser

import (
	"reflect"
	"testing"
)

// TestParseGrantObjectACL: GRANT and REVOKE on the object classes ObjectACL
// covers, and nil for the ones with a field of their own. M0146-0161a.
func TestParseGrantObjectACL(t *testing.T) {
	name := func(schema, n string) ObjectName { return ObjectName{Schema: schema, Name: n} }
	int4 := []FunctionArg{{Type: ColumnType{Name: "int"}}}
	for _, tc := range []struct {
		sql  string
		want *ObjectACLChange
	}{
		{"GRANT SELECT, INSERT ON t, s.u TO bar, PUBLIC", &ObjectACLChange{ObjClass: "table",
			Privileges: []string{"SELECT", "INSERT"}, Objects: []ObjectName{name("", "t"), name("s", "u")}, Grantees: []string{"bar", "public"}}},
		{"REVOKE GRANT OPTION FOR ALL PRIVILEGES ON TABLE foo FROM GROUP bar GRANTED BY CURRENT_USER CASCADE", &ObjectACLChange{Revoke: true, GrantOptionFor: true,
			ObjClass: "table", Privileges: []string{"ALL PRIVILEGES"}, Objects: []ObjectName{name("", "foo")}, Grantees: []string{"bar"}, GrantedBy: "current_user", Cascade: true}},
		{`GRANT USAGE ON SEQUENCE "to" TO Bar, "Bar" WITH GRANT OPTION`, &ObjectACLChange{ObjClass: "sequence",
			Privileges: []string{"USAGE"}, Objects: []ObjectName{name("", "to")}, Grantees: []string{"bar", "Bar"}, WithGrantOption: true}},
		{"GRANT SELECT ON ALL TABLES IN SCHEMA a, b TO bar", &ObjectACLChange{ObjClass: "table", AllInSchema: true,
			Privileges: []string{"SELECT"}, Objects: []ObjectName{name("", "a"), name("", "b")}, Grantees: []string{"bar"}}},
		{"GRANT EXECUTE ON FUNCTION s.f(int), g TO bar", &ObjectACLChange{ObjClass: "function", Privileges: []string{"EXECUTE"},
			Routines: []DropFunctionItem{{Name: name("s", "f"), Args: int4}, {Name: name("", "g")}}, Grantees: []string{"bar"}}},
		{"GRANT USAGE ON FOREIGN DATA WRAPPER w TO bar", &ObjectACLChange{ObjClass: "foreign-data wrapper",
			Privileges: []string{"USAGE"}, Objects: []ObjectName{name("", "w")}, Grantees: []string{"bar"}}},
		{"GRANT SELECT(a), INSERT ON t TO bar", &ObjectACLChange{ObjClass: "table",
			Privileges: []string{"INSERT"}, Objects: []ObjectName{name("", "t")}, Grantees: []string{"bar"}}},
		{"GRANT SELECT(a) ON t TO bar", &ObjectACLChange{ObjClass: "table", Objects: []ObjectName{name("", "t")}, Grantees: []string{"bar"}}},
		{"GRANT TEMP ON DATABASE postgres TO PUBLIC", nil},
		{"GRANT USAGE ON LANGUAGE sql TO bar", nil},
		{"GRANT a TO b", nil},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", tc.sql, err)
		}
		got := stmts[0].(*CompatNoopStmt).ObjectACL
		if got != nil {
			for i := range got.Objects {
				got.Objects[i] = name(got.Objects[i].Schema, got.Objects[i].Name)
			}
			for i, r := range got.Routines {
				got.Routines[i].Name = name(r.Name.Schema, r.Name.Name)
				for j, a := range r.Args {
					r.Args[j] = FunctionArg{Type: ColumnType{Name: a.Type.Name}}
				}
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q:\n got %+v\nwant %+v", tc.sql, got, tc.want)
		}
	}
}

func TestParseCreateOperatorArgTypes(t *testing.T) {
	sql := `CREATE OPERATOR @#@
        (leftarg = int8, rightarg = int8, procedure = int8xor)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("Expected 1 stmt, got %d", len(stmts))
	}
	ns, ok := stmts[0].(*CompatNoopStmt)
	if !ok {
		t.Fatalf("Expected *CompatNoopStmt, got %T", stmts[0])
	}
	if ns.ObjType != "operator" {
		t.Errorf("ObjType = %q, want %q", ns.ObjType, "operator")
	}
	if ns.ObjName.Name != "@#@" {
		t.Errorf("ObjName.Name = %q, want %q", ns.ObjName.Name, "@#@")
	}
	if len(ns.ArgTypes) != 2 {
		t.Fatalf("ArgTypes len = %d, want 2: %v", len(ns.ArgTypes), ns.ArgTypes)
	}
	if ns.ArgTypes[0] != "int8" {
		t.Errorf("ArgTypes[0] = %q, want %q", ns.ArgTypes[0], "int8")
	}
	if ns.ArgTypes[1] != "int8" {
		t.Errorf("ArgTypes[1] = %q, want %q", ns.ArgTypes[1], "int8")
	}
}

// TestParseCreateOperatorExtendedClauses verifies the DU-002 slice 407
// extension of the CREATE OPERATOR key-value scanner: COMMUTATOR/NEGATOR
// (both the bare-symbol and pg_dump-emitted OPERATOR(schema.op) forms),
// RESTRICT/JOIN function references, and the bare MERGES/HASHES flags.
func TestParseCreateOperatorExtendedClauses(t *testing.T) {
	sql := `CREATE OPERATOR public.=== (
        FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4,
        COMMUTATOR = OPERATOR(public.===),
        NEGATOR = !==,
        RESTRICT = eqsel, JOIN = eqjoinsel,
        MERGES, HASHES
    )`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("Expected 1 stmt, got %d", len(stmts))
	}
	ns, ok := stmts[0].(*CompatNoopStmt)
	if !ok {
		t.Fatalf("Expected *CompatNoopStmt, got %T", stmts[0])
	}
	if ns.OpCommutatorName.Schema != "public" || ns.OpCommutatorName.Name != "===" {
		t.Errorf("OpCommutatorName = %+v, want {public ===}", ns.OpCommutatorName)
	}
	if ns.OpNegatorName.Name != "!==" {
		t.Errorf("OpNegatorName = %+v, want {!==}", ns.OpNegatorName)
	}
	if ns.OpRestrictFuncName.Name != "eqsel" {
		t.Errorf("OpRestrictFuncName = %+v, want {eqsel}", ns.OpRestrictFuncName)
	}
	if ns.OpJoinFuncName.Name != "eqjoinsel" {
		t.Errorf("OpJoinFuncName = %+v, want {eqjoinsel}", ns.OpJoinFuncName)
	}
	if !ns.OpCanMerge {
		t.Error("OpCanMerge = false, want true")
	}
	if !ns.OpCanHash {
		t.Error("OpCanHash = false, want true")
	}
}

// TestParseCreateOperatorFamily verifies CREATE OPERATOR FAMILY name USING
// method captures ObjType/ObjName/OpFamilyMethod (DU-002 slice 408). Unlike
// CREATE OPERATOR CLASS, the grammar has no AS clause.
func TestParseCreateOperatorFamily(t *testing.T) {
	stmts, err := Parse("CREATE OPERATOR FAMILY myschema.op_family USING btree")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("Expected 1 stmt, got %d", len(stmts))
	}
	ns, ok := stmts[0].(*CompatNoopStmt)
	if !ok {
		t.Fatalf("Expected *CompatNoopStmt, got %T", stmts[0])
	}
	if ns.ObjType != "operator family" {
		t.Errorf("ObjType = %q, want %q", ns.ObjType, "operator family")
	}
	if ns.ObjName.Schema != "myschema" || ns.ObjName.Name != "op_family" {
		t.Errorf("ObjName = %+v, want {myschema op_family}", ns.ObjName)
	}
	if ns.OpFamilyMethod != "btree" {
		t.Errorf("OpFamilyMethod = %q, want %q", ns.OpFamilyMethod, "btree")
	}
}

// TestParseCreateOperatorFamilyUnqualified verifies a bare (unqualified)
// family name parses with an empty Schema, mirroring the other CREATE
// OPERATOR FAMILY test. DU-002 slice 408.
func TestParseCreateOperatorFamilyUnqualified(t *testing.T) {
	stmts, err := Parse("CREATE OPERATOR FAMILY op_family USING gist;")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	ns, ok := stmts[0].(*CompatNoopStmt)
	if !ok {
		t.Fatalf("Expected *CompatNoopStmt, got %T", stmts[0])
	}
	if ns.ObjName.Schema != "" || ns.ObjName.Name != "op_family" {
		t.Errorf("ObjName = %+v, want {\"\" op_family}", ns.ObjName)
	}
	if ns.OpFamilyMethod != "gist" {
		t.Errorf("OpFamilyMethod = %q, want %q", ns.OpFamilyMethod, "gist")
	}
}

// TestParseCreateOperatorClassStillWorks guards against the new "family"
// branch shadowing the pre-existing CREATE OPERATOR CLASS parse path.
// DU-002 slice 408.
func TestParseCreateOperatorClassStillWorks(t *testing.T) {
	stmts, err := Parse("CREATE OPERATOR CLASS my_opclass FOR TYPE int4 USING hash AS FUNCTION 2 my_hash_func(int4)")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	oc, ok := stmts[0].(*CreateOpClassStmt)
	if !ok {
		t.Fatalf("Expected *CreateOpClassStmt, got %T", stmts[0])
	}
	if oc.Name != "my_opclass" {
		t.Errorf("Name = %q, want %q", oc.Name, "my_opclass")
	}
}

// TestParseCreateOperatorClassFullShape verifies the DU-002 (M0119-0004)
// extension captures the schema-qualified name, USING method, an explicit
// FAMILY clause, and a STORAGE entry — the shape needed to populate a real
// pg_opclass row (upstream's own `op_class_empty` 002_pg_dump.pl fixture).
func TestParseCreateOperatorClassFullShape(t *testing.T) {
	stmts, err := Parse("CREATE OPERATOR CLASS dump_test.op_class_empty FOR TYPE bigint USING btree FAMILY dump_test.op_family AS STORAGE bigint")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	oc, ok := stmts[0].(*CreateOpClassStmt)
	if !ok {
		t.Fatalf("Expected *CreateOpClassStmt, got %T", stmts[0])
	}
	if oc.Schema != "dump_test" || oc.Name != "op_class_empty" {
		t.Errorf("Schema/Name = %q/%q, want dump_test/op_class_empty", oc.Schema, oc.Name)
	}
	if oc.ForType != "bigint" {
		t.Errorf("ForType = %q, want bigint", oc.ForType)
	}
	if oc.Method != "btree" {
		t.Errorf("Method = %q, want btree", oc.Method)
	}
	if oc.FamilySchema != "dump_test" || oc.FamilyName != "op_family" {
		t.Errorf("FamilySchema/FamilyName = %q/%q, want dump_test/op_family", oc.FamilySchema, oc.FamilyName)
	}
	if oc.StorageType != "bigint" {
		t.Errorf("StorageType = %q, want bigint", oc.StorageType)
	}
	if oc.IsDefault {
		t.Errorf("IsDefault = true, want false (no DEFAULT keyword)")
	}
}

// TestParseCreateOperatorClassDefaultKeyword verifies the DEFAULT keyword
// and an unqualified (no schema, no FAMILY clause) name parse correctly,
// exercising the auto-create-family path's parse-side prerequisites.
func TestParseCreateOperatorClassDefaultKeyword(t *testing.T) {
	stmts, err := Parse("CREATE OPERATOR CLASS op_class_custom DEFAULT FOR TYPE int4 USING btree AS STORAGE int4")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	oc, ok := stmts[0].(*CreateOpClassStmt)
	if !ok {
		t.Fatalf("Expected *CreateOpClassStmt, got %T", stmts[0])
	}
	if !oc.IsDefault {
		t.Errorf("IsDefault = false, want true")
	}
	if oc.Schema != "" || oc.Name != "op_class_custom" {
		t.Errorf("Schema/Name = %q/%q, want \"\"/op_class_custom", oc.Schema, oc.Name)
	}
	if oc.FamilyName != "" {
		t.Errorf("FamilyName = %q, want \"\" (FAMILY clause omitted)", oc.FamilyName)
	}
}

// TestParseCreateOperatorClassForOrderBy verifies an OPERATOR entry's
// opclass_purpose "FOR ORDER BY family_name" clause is captured on the
// member (SortFamilySchema/SortFamilyName) instead of parsed-and-discarded
// — closes the loop #37/#39 ledger rows' "FOR ORDER BY" deferral. DU-002
// (M0119-0004) slice 414.
func TestParseCreateOperatorClassForOrderBy(t *testing.T) {
	stmts, err := Parse(`CREATE OPERATOR CLASS my_opclass FOR TYPE int4 USING btree AS
		OPERATOR 1 ~=~ (int4, int4) FOR ORDER BY dump_test.sort_family,
		OPERATOR 2 = (int4, int4) FOR SEARCH,
		OPERATOR 3 <> (int4, int4)`)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	oc, ok := stmts[0].(*CreateOpClassStmt)
	if !ok {
		t.Fatalf("Expected *CreateOpClassStmt, got %T", stmts[0])
	}
	if len(oc.Members) != 3 {
		t.Fatalf("Members = %d, want 3", len(oc.Members))
	}
	m0 := oc.Members[0]
	if m0.SortFamilySchema != "dump_test" || m0.SortFamilyName != "sort_family" {
		t.Errorf("Members[0] SortFamilySchema/SortFamilyName = %q/%q, want dump_test/sort_family", m0.SortFamilySchema, m0.SortFamilyName)
	}
	if m1 := oc.Members[1]; m1.SortFamilyName != "" {
		t.Errorf("Members[1] (FOR SEARCH) SortFamilyName = %q, want \"\"", m1.SortFamilyName)
	}
	if m2 := oc.Members[2]; m2.SortFamilyName != "" {
		t.Errorf("Members[2] (bare, no opclass_purpose) SortFamilyName = %q, want \"\"", m2.SortFamilyName)
	}
}

// TestParseAlterOperatorFamilyAdd verifies the ADD form (loose OPERATOR/
// FUNCTION members attached directly to a family, opclasscmds.c
// AlterOpFamilyAdd) parses into a real AlterOpFamilyAddStmt — previously
// this whole statement (ADD and DROP alike) was a full no-op consumed to
// ';'. Mirrors the upstream 002_pg_dump.pl `op_family` fixture's own ADD
// list shape (explicit operand types, a FOR ORDER BY clause, and an
// explicit FUNCTION arg-type override). DU-002 (M0119-0004).
func TestParseAlterOperatorFamilyAdd(t *testing.T) {
	stmts, err := Parse(`ALTER OPERATOR FAMILY dump_test.op_family USING btree ADD
		OPERATOR 1 < (int4, int4) FOR ORDER BY dump_test.sort_family,
		OPERATOR 3 = (int4, int4),
		FUNCTION 1 (int4, int4) btint4cmp(int4, int4)`)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	af, ok := stmts[0].(*AlterOpFamilyAddStmt)
	if !ok {
		t.Fatalf("Expected *AlterOpFamilyAddStmt, got %T", stmts[0])
	}
	if af.Schema != "dump_test" || af.Name != "op_family" {
		t.Errorf("Schema/Name = %q/%q, want dump_test/op_family", af.Schema, af.Name)
	}
	if af.Method != "btree" {
		t.Errorf("Method = %q, want btree", af.Method)
	}
	if len(af.Members) != 3 {
		t.Fatalf("Members = %d, want 3", len(af.Members))
	}
	m0 := af.Members[0]
	if m0.IsFunction || m0.Number != 1 || m0.Name != "<" || !m0.HasExplicitArgTypes {
		t.Errorf("Members[0] = %+v, want OPERATOR 1 < with explicit arg types", m0)
	}
	if m0.LeftType != "int4" || m0.RightType != "int4" {
		t.Errorf("Members[0] LeftType/RightType = %q/%q, want int4/int4", m0.LeftType, m0.RightType)
	}
	if m0.SortFamilySchema != "dump_test" || m0.SortFamilyName != "sort_family" {
		t.Errorf("Members[0] SortFamilySchema/SortFamilyName = %q/%q, want dump_test/sort_family", m0.SortFamilySchema, m0.SortFamilyName)
	}
	m1 := af.Members[1]
	if m1.SortFamilyName != "" {
		t.Errorf("Members[1] SortFamilyName = %q, want \"\" (no FOR ORDER BY)", m1.SortFamilyName)
	}
	m2 := af.Members[2]
	if !m2.IsFunction || m2.Number != 1 || m2.Name != "btint4cmp" || m2.LeftType != "int4" || m2.RightType != "int4" {
		t.Errorf("Members[2] = %+v, want FUNCTION 1 (int4,int4) btint4cmp", m2)
	}
}

// TestParseAlterOperatorFamilyAddRequiresArgTypes verifies an OPERATOR entry
// with no explicit (lefttype, righttype) parses successfully (the grammar
// itself allows omitting them — HasExplicitArgTypes just comes back false)
// since PG raises "operator argument types must be specified in ALTER
// OPERATOR FAMILY" at DDL-execution time (opclasscmds.c), not during
// parsing/analysis.
func TestParseAlterOperatorFamilyAddRequiresArgTypes(t *testing.T) {
	stmts, err := Parse(`ALTER OPERATOR FAMILY dump_test.op_family USING btree ADD OPERATOR 1 <`)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	af, ok := stmts[0].(*AlterOpFamilyAddStmt)
	if !ok {
		t.Fatalf("Expected *AlterOpFamilyAddStmt, got %T", stmts[0])
	}
	if len(af.Members) != 1 || af.Members[0].HasExplicitArgTypes {
		t.Errorf("Members = %+v, want one entry with HasExplicitArgTypes=false", af.Members)
	}
}

// TestParseAlterOperatorFamilyDrop verifies the DROP form (opclasscmds.c
// AlterOpFamilyDrop) parses into a real AlterOpFamilyDropStmt — the
// opclass_drop grammar (gram.y) is narrower than the ADD form's
// opclass_item: a mandatory strategy/support number and a mandatory
// parenthesized type list, no operator/function name.
func TestParseAlterOperatorFamilyDrop(t *testing.T) {
	stmts, err := Parse(`ALTER OPERATOR FAMILY dump_test.op_family_loose USING btree DROP
		OPERATOR 1 (int8),
		FUNCTION 1 (int8, int8)`)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	af, ok := stmts[0].(*AlterOpFamilyDropStmt)
	if !ok {
		t.Fatalf("Expected *AlterOpFamilyDropStmt, got %T", stmts[0])
	}
	if af.Schema != "dump_test" || af.Name != "op_family_loose" {
		t.Errorf("Schema/Name = %q/%q, want dump_test/op_family_loose", af.Schema, af.Name)
	}
	if af.Method != "btree" {
		t.Errorf("Method = %q, want btree", af.Method)
	}
	if len(af.Members) != 2 {
		t.Fatalf("Members = %d, want 2", len(af.Members))
	}
	m0 := af.Members[0]
	if m0.IsFunction || m0.Number != 1 || m0.LeftType != "int8" || m0.RightType != "int8" {
		t.Errorf("Members[0] = %+v, want OPERATOR 1 (int8) with righttype defaulted to int8", m0)
	}
	m1 := af.Members[1]
	if !m1.IsFunction || m1.Number != 1 || m1.LeftType != "int8" || m1.RightType != "int8" {
		t.Errorf("Members[1] = %+v, want FUNCTION 1 (int8,int8)", m1)
	}
}

// TestParseAlterOperatorFamilyDropRequiresParens verifies a malformed DROP
// tail (missing the mandatory type-list parens) tolerantly falls back to the
// accepted-and-ignored no-op stub rather than a hard parse error, matching
// every other unrecognized ALTER OPERATOR CLASS|FAMILY tail (RENAME TO,
// OWNER TO, etc. — see TestParseAlterOperatorOwnerToIsNoop).
func TestParseAlterOperatorFamilyDropRequiresParens(t *testing.T) {
	stmts, err := Parse(`ALTER OPERATOR FAMILY dump_test.op_family_loose USING btree DROP OPERATOR 1`)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	af, ok := stmts[0].(*AlterOpFamilyDropStmt)
	if !ok {
		t.Fatalf("Expected *AlterOpFamilyDropStmt, got %T", stmts[0])
	}
	if len(af.Members) != 0 {
		t.Errorf("Members = %+v, want none (missing parens stops the scan)", af.Members)
	}
}

// TestParseCreateOperatorUnary verifies a LEFTARG-omitted (prefix/unary)
// CREATE OPERATOR parses with an empty ArgTypes[0], matching PG's grammar
// (RIGHTARG is always required — postfix operators were removed in PG14).
func TestParseCreateOperatorUnary(t *testing.T) {
	sql := `CREATE OPERATOR @@- (FUNCTION = int4um, RIGHTARG = int4)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	ns, ok := stmts[0].(*CompatNoopStmt)
	if !ok {
		t.Fatalf("Expected *CompatNoopStmt, got %T", stmts[0])
	}
	if len(ns.ArgTypes) != 2 || ns.ArgTypes[0] != "" || ns.ArgTypes[1] != "int4" {
		t.Errorf("ArgTypes = %v, want [\"\" int4]", ns.ArgTypes)
	}
}

// TestParseAlterOperatorSet verifies the ALTER OPERATOR ... SET (...) form
// (AlterOperator, operatorcmds.c) parses into AlterOperatorSetStmt with all
// six option kinds, closing the slice-407 ledger follow-up.
func TestParseAlterOperatorSet(t *testing.T) {
	sql := `ALTER OPERATOR public.=== (int4, int4) SET (
        RESTRICT = eqsel, JOIN = eqjoinsel,
        COMMUTATOR = OPERATOR(public.===),
        NEGATOR = !==,
        MERGES, HASHES = false
    )`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("Expected 1 stmt, got %d", len(stmts))
	}
	s, ok := stmts[0].(*AlterOperatorSetStmt)
	if !ok {
		t.Fatalf("Expected *AlterOperatorSetStmt, got %T", stmts[0])
	}
	if s.Name.Schema != "public" || s.Name.Name != "===" {
		t.Errorf("Name = %+v, want {public ===}", s.Name)
	}
	if s.LeftType != "int4" || s.RightType != "int4" {
		t.Errorf("LeftType/RightType = %q/%q, want int4/int4", s.LeftType, s.RightType)
	}
	if !s.RestrictSet || s.Restrict.Name != "eqsel" {
		t.Errorf("Restrict = set=%v name=%q, want set=true name=eqsel", s.RestrictSet, s.Restrict.Name)
	}
	if !s.JoinSet || s.Join.Name != "eqjoinsel" {
		t.Errorf("Join = set=%v name=%q, want set=true name=eqjoinsel", s.JoinSet, s.Join.Name)
	}
	if !s.CommutatorSet || s.Commutator.Schema != "public" || s.Commutator.Name != "===" {
		t.Errorf("Commutator = set=%v %+v, want set=true {public ===}", s.CommutatorSet, s.Commutator)
	}
	if !s.NegatorSet || s.Negator.Name != "!==" {
		t.Errorf("Negator = set=%v name=%q, want set=true name=!==", s.NegatorSet, s.Negator.Name)
	}
	if s.Merges == nil || !*s.Merges {
		t.Errorf("Merges = %v, want true", s.Merges)
	}
	if s.Hashes == nil || *s.Hashes {
		t.Errorf("Hashes = %v, want false", s.Hashes)
	}
}

// TestParseAlterOperatorSetRestrictNone verifies `SET (RESTRICT = NONE)`
// clears the estimator (RestrictSet true, Restrict zero-valued) and that a
// unary operator's NONE left-arg parses.
func TestParseAlterOperatorSetRestrictNone(t *testing.T) {
	sql := `ALTER OPERATOR @@- (NONE, int4) SET (RESTRICT = NONE)`
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	s, ok := stmts[0].(*AlterOperatorSetStmt)
	if !ok {
		t.Fatalf("Expected *AlterOperatorSetStmt, got %T", stmts[0])
	}
	if s.LeftType != "" || s.RightType != "int4" {
		t.Errorf("LeftType/RightType = %q/%q, want \"\"/int4", s.LeftType, s.RightType)
	}
	if !s.RestrictSet || s.Restrict.Name != "" {
		t.Errorf("Restrict = set=%v name=%q, want set=true name=\"\"", s.RestrictSet, s.Restrict.Name)
	}
}

// TestParseAlterOperatorSetImmutableAttr verifies LEFTARG/RIGHTARG/FUNCTION/
// PROCEDURE raise a syntax error inside ALTER OPERATOR SET (immutable after
// CREATE, mirroring AlterOperator's own rejection).
func TestParseAlterOperatorSetImmutableAttr(t *testing.T) {
	for _, attr := range []string{"leftarg", "rightarg", "function", "procedure"} {
		sql := `ALTER OPERATOR === (int4, int4) SET (` + attr + ` = int4eq)`
		if _, err := Parse(sql); err == nil {
			t.Errorf("attr %q: expected parse error, got none", attr)
		}
	}
}

// TestParseAlterOperatorOwnerToIsNoop verifies ALTER OPERATOR ... OWNER TO
// still parses as the pre-existing no-op compat stub (goopg does not track
// per-operator ownership changes at ALTER time).
func TestParseAlterOperatorOwnerToIsNoop(t *testing.T) {
	for _, sql := range []string{
		`ALTER OPERATOR === (int4, int4) OWNER TO someone`,
		`ALTER OPERATOR === (int4, int4) SET SCHEMA other`,
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("%q: Parse error: %v", sql, err)
		}
		// A bare *AlterTableStmt no-op stub (no Name) used to reach the
		// executor's generic ALTER TABLE path, which tried to resolve the
		// empty relation name and raised a spurious 42P01 instead of
		// succeeding silently — CompatNoopStmt short-circuits before any
		// lookup happens.
		if _, ok := stmts[0].(*CompatNoopStmt); !ok {
			t.Errorf("%q: Expected *CompatNoopStmt (no-op stub), got %T", sql, stmts[0])
		}
	}
}

func TestParseAlterOperatorClass(t *testing.T) {
	name := ObjectName{Schema: "s", Name: "o"}
	for sql, want := range map[string]AlterOpClassStmt{
		`ALTER OPERATOR CLASS s.o USING btree OWNER TO someone`:       {Kind: "operator class", Name: name, Method: "btree", NewOwner: "someone"},
		`ALTER OPERATOR CLASS s.o USING hash OWNER TO CURRENT_USER`:   {Kind: "operator class", Name: name, Method: "hash", NewOwner: "current_user"},
		`ALTER OPERATOR FAMILY s.o USING btree RENAME TO p`:           {Kind: "operator family", Name: name, Method: "btree", NewName: "p"},
		`ALTER OPERATOR FAMILY s.o USING btree SET SCHEMA t`:          {Kind: "operator family", Name: name, Method: "btree", NewSchema: "t"},
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		got, ok := stmts[0].(*AlterOpClassStmt)
		if !ok {
			t.Errorf("%s: got %T", sql, stmts[0])
			continue
		}
		got.pos = 0
		got.Name.pos = 0
		if *got != want {
			t.Errorf("%s: %+v, want %+v", sql, *got, want)
		}
	}
	for _, sql := range []string{`ALTER OPERATOR CLASS o USING btree`, `ALTER OPERATOR FAMILY o USING btree OWNER someone`} {
		if _, err := Parse(sql); err == nil {
			t.Errorf("%s: no error", sql)
		}
	}
}
