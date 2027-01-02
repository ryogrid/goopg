package executor

import (
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestCreateOperatorCommutatorNegatorBackPatch verifies the two-pass
// forward-reference resolution (mirroring PG's get_other_operator/
// OperatorShellMake/OperatorUpd, pg_operator.c): a CREATE OPERATOR whose
// NEGATOR names an operator that does not exist yet forward-declares a
// shell (FuncOID==0, excluded from pg_dump output) purely to mint a stable
// OID, and back-patches that shell's own NegatorOID to point back — so a
// later CREATE OPERATOR statement defining the referenced operator (which
// reuses the shell's OID, since RegisterUserOperator is idempotent by key)
// comes out already linked in both directions despite only one statement
// declaring NEGATOR explicitly. DU-002 slice 407.
func TestCreateOperatorCommutatorNegatorBackPatch(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()

	if err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4, NEGATOR = public.!==)`); err != nil {
		t.Fatalf("first CREATE OPERATOR: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	eqOp, ok := im.LookupUserOperator("public", "===", "int4", "int4")
	if !ok {
		t.Fatal("=== not registered")
	}
	shell, ok := im.LookupUserOperator("public", "!==", "int4", "int4")
	if !ok {
		t.Fatal("!== shell not registered")
	}
	if shell.FuncOID != 0 {
		t.Errorf("!== shell FuncOID = %d, want 0 (unfilled shell)", shell.FuncOID)
	}
	if eqOp.NegatorOID != shell.OID {
		t.Errorf("===.NegatorOID = %d, want shell OID %d", eqOp.NegatorOID, shell.OID)
	}
	if shell.NegatorOID != eqOp.OID {
		t.Errorf("!== shell.NegatorOID = %d, want back-patched to ===.OID %d", shell.NegatorOID, eqOp.OID)
	}

	// A pg_operator.VirtualRows call before the shell is filled in must skip
	// it entirely (mirrors real PG's dumpOpr skipping an invalid oprcode).
	rows := pgOperatorVirtualRows(t, im)
	if len(rows) != 1 {
		t.Fatalf("VirtualRows before fill-in = %d rows, want 1 (shell excluded): %v", len(rows), rows)
	}

	if err := runDDL(t, ctx, `CREATE OPERATOR public.!== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("second CREATE OPERATOR: %v", err)
	}
	neOp, ok := im.LookupUserOperator("public", "!==", "int4", "int4")
	if !ok {
		t.Fatal("!== not registered after fill-in")
	}
	if neOp.OID != shell.OID {
		t.Errorf("!== OID changed on fill-in: got %d, want reused shell OID %d", neOp.OID, shell.OID)
	}
	if neOp.FuncOID == 0 {
		t.Error("!== FuncOID still 0 after fill-in")
	}
	if neOp.NegatorOID != eqOp.OID {
		t.Errorf("!==.NegatorOID = %d, want %d (preserved across fill-in)", neOp.NegatorOID, eqOp.OID)
	}

	rows = pgOperatorVirtualRows(t, im)
	if len(rows) != 2 {
		t.Fatalf("VirtualRows after fill-in = %d rows, want 2: %v", len(rows), rows)
	}
}

// TestCreateOperatorSelfCommutator verifies a symmetric operator declaring
// itself as its own COMMUTATOR (e.g. "=") resolves without creating a
// shell, mirroring PG's selfCommutator handling in OperatorCreate.
func TestCreateOperatorSelfCommutator(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4, COMMUTATOR = public.===)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	op, ok := im.LookupUserOperator("public", "===", "int4", "int4")
	if !ok {
		t.Fatal("=== not registered")
	}
	if op.CommutatorOID != op.OID {
		t.Errorf("CommutatorOID = %d, want self OID %d", op.CommutatorOID, op.OID)
	}
}

// TestCreateOperatorSelfNegatorRejected verifies PG's "operator cannot be
// its own negator" rejection (OperatorCreate, pg_operator.c) — unlike
// self-commutator, self-negation is nonsensical and always an error.
func TestCreateOperatorSelfNegatorRejected(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4, NEGATOR = public.===)`)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "cannot be its own negator") {
		t.Errorf("error = %v, want mention of 'cannot be its own negator'", err)
	}
}

// TestDropOperatorSurvivesAcrossRestart mirrors what a restart looks like
// from DROP OPERATOR's point of view: the operator is present ONLY in the
// dedicated catalog.UserOperator registry (as RegisterUserOperatorDuringRecovery
// leaves it after WAL replay — see internal/initdb/operator_ddl_recovery_test.go),
// with no corresponding compatObjects["operator"] entry (that ephemeral
// registry is never repopulated by recovery). Loop #66 fix: DROP OPERATOR's
// existence check must key off LookupUserOperator (restart-durable since
// loop #65), not off the compat registry alone — the prior compat-registry-only
// gate spuriously raised 42883 for ANY operator surviving a restart (first
// noticed with the symbol "=#=" and misdiagnosed as a lexer quirk; reproduces
// identically for a plain symbol like "~~~", see deferral ledger).
func TestDropOperatorSurvivesAcrossRestart(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	im := ctx.Catalog.(*catalog.InMemory)

	im.RegisterUserOperatorDuringRecovery(&catalog.UserOperator{
		OID: 40950, Name: "~~~", LeftType: "int4", RightType: "int4", FuncOID: 40951, Owner: 10,
	}, "public")

	if _, ok := im.LookupUserOperator("public", "~~~", "int4", "int4"); !ok {
		t.Fatal("setup: operator not registered via recovery path")
	}

	if err := runDDL(t, ctx, `DROP OPERATOR public.~~~ (int4, int4)`); err != nil {
		t.Fatalf("DROP OPERATOR on a recovery-only-registered operator: %v", err)
	}

	if _, ok := im.LookupUserOperator("public", "~~~", "int4", "int4"); ok {
		t.Error("operator still present after DROP OPERATOR")
	}

	// A genuinely unknown operator must still 42883.
	err := runDDL(t, ctx, `DROP OPERATOR public.~~~ (int4, int4)`)
	if err == nil {
		t.Fatal("expected 42883 on re-drop of an already-dropped operator, got nil")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error = %v, want 'does not exist'", err)
	}
}

// TestCreateOperatorUnaryAndValidation exercises the unary (prefix) operator
// form (LEFTARG omitted, RIGHTARG required) and OperatorValidateParams-style
// attribute checks (operatorcmds.c): COMMUTATOR requires a binary operator;
// HASHES/MERGES require a boolean-returning function.
func TestCreateOperatorUnaryAndValidation(t *testing.T) {
	newCtx := func() *Context {
		c := NewContext()
		c.Catalog = catalog.NewInMemory()
		return c
	}

	t.Run("unary ok", func(t *testing.T) {
		ctx := newCtx()
		if err := runDDL(t, ctx, `CREATE OPERATOR public.@-@ (FUNCTION = int4um, RIGHTARG = int4)`); err != nil {
			t.Fatalf("unary CREATE OPERATOR: %v", err)
		}
		im := ctx.Catalog.(*catalog.InMemory)
		op, ok := im.LookupUserOperator("public", "@-@", "", "int4")
		if !ok {
			t.Fatal("@-@ not registered")
		}
		rows := pgOperatorVirtualRows(t, im)
		found := false
		for _, r := range rows {
			if r[1] == "@-@" {
				found = true
				if r[4] != "l" {
					t.Errorf("oprkind = %q, want %q (unary/prefix)", r[4], "l")
				}
				if r[7] != "0" {
					t.Errorf("oprleft = %q, want \"0\" (no left arg)", r[7])
				}
			}
		}
		if !found {
			t.Fatal("@-@ row missing from VirtualRows")
		}
		_ = op
	})

	t.Run("postfix rejected", func(t *testing.T) {
		ctx := newCtx()
		err := runDDL(t, ctx, `CREATE OPERATOR public.@! (FUNCTION = int4eq, LEFTARG = int4)`)
		if err == nil || !strings.Contains(err.Error(), "right argument type must be specified") {
			t.Fatalf("error = %v, want postfix-rejection message", err)
		}
	})

	t.Run("commutator on unary rejected", func(t *testing.T) {
		ctx := newCtx()
		err := runDDL(t, ctx, `CREATE OPERATOR public.@-@ (FUNCTION = int4um, RIGHTARG = int4, COMMUTATOR = public.@-@)`)
		if err == nil || !strings.Contains(err.Error(), "only binary operators can have commutators") {
			t.Fatalf("error = %v, want binary-only commutator message", err)
		}
	})

	t.Run("hashes on non-boolean rejected", func(t *testing.T) {
		ctx := newCtx()
		err := runDDL(t, ctx, `CREATE OPERATOR public.%%% (FUNCTION = int4pl, LEFTARG = int4, RIGHTARG = int4, HASHES)`)
		if err == nil || !strings.Contains(err.Error(), "only boolean operators can hash") {
			t.Fatalf("error = %v, want boolean-only hash message", err)
		}
	})

	t.Run("merges and hashes on boolean binary op accepted", func(t *testing.T) {
		ctx := newCtx()
		if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4, MERGES, HASHES)`); err != nil {
			t.Fatalf("CREATE OPERATOR: %v", err)
		}
		im := ctx.Catalog.(*catalog.InMemory)
		op, ok := im.LookupUserOperator("public", "~=~", "int4", "int4")
		if !ok {
			t.Fatal("~=~ not registered")
		}
		if !op.CanMerge || !op.CanHash {
			t.Errorf("CanMerge=%v CanHash=%v, want both true", op.CanMerge, op.CanHash)
		}
	})
}

// pgOperatorVirtualRows invokes pg_operator's VirtualRows function through
// the catalog table registry, mirroring how pg_dump's getOperators reads it.
func pgOperatorVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_operator"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_operator virtual table/VirtualRows not found")
	}
	// The view leads with every pg_operator.dat row (M0149-0001h1a19);
	// these tests inspect the CREATE OPERATOR rows that follow.
	rows := tbl.VirtualRows()
	seed := len(catalog.PGOperatorAllEntries())
	if len(rows) < seed {
		t.Fatalf("pg_operator has %d rows, fewer than the %d seeded", len(rows), seed)
	}
	return rows[seed:]
}

// TestAlterOperatorSetRestrictJoin verifies RESTRICT/JOIN can be changed
// freely after CREATE (unlike COMMUTATOR/NEGATOR/MERGES/HASHES), including
// clearing via `= NONE`, mirroring AlterOperator (operatorcmds.c).
func TestAlterOperatorSetRestrictJoin(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	op, ok := im.LookupUserOperator("public", "===", "int4", "int4")
	if !ok {
		t.Fatal("=== not registered")
	}
	if op.RestrictOID != 0 || op.JoinOID != 0 {
		t.Fatalf("expected unset RESTRICT/JOIN before ALTER, got %d/%d", op.RestrictOID, op.JoinOID)
	}

	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (RESTRICT = eqsel, JOIN = eqjoinsel)`); err != nil {
		t.Fatalf("ALTER OPERATOR SET: %v", err)
	}
	if op.RestrictOID == 0 || op.JoinOID == 0 {
		t.Fatalf("expected RESTRICT/JOIN set after ALTER, got %d/%d", op.RestrictOID, op.JoinOID)
	}

	// Changing to a different estimator is allowed (unlike commutator/negator).
	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (JOIN = neqjoinsel)`); err != nil {
		t.Fatalf("ALTER OPERATOR SET (change join): %v", err)
	}

	// Clearing via NONE.
	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (RESTRICT = NONE)`); err != nil {
		t.Fatalf("ALTER OPERATOR SET (clear restrict): %v", err)
	}
	if op.RestrictOID != 0 {
		t.Errorf("RestrictOID = %d after SET NONE, want 0", op.RestrictOID)
	}
}

// TestAlterOperatorSetCommutatorNegatorOnceOnly verifies COMMUTATOR/NEGATOR
// can be set once via ALTER (with back-patching, mirroring CREATE OPERATOR),
// a no-op restatement of the same value is allowed, but changing to a
// different value is rejected — matching AlterOperator's "cannot be changed
// if it has already been set" behaviour.
func TestAlterOperatorSetCommutatorNegatorOnceOnly(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR ===: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR public.!== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR !==: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	eqOp, _ := im.LookupUserOperator("public", "===", "int4", "int4")
	neOp, _ := im.LookupUserOperator("public", "!==", "int4", "int4")

	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (NEGATOR = public.!==)`); err != nil {
		t.Fatalf("ALTER OPERATOR SET NEGATOR: %v", err)
	}
	if eqOp.NegatorOID != neOp.OID {
		t.Errorf("===.NegatorOID = %d, want %d", eqOp.NegatorOID, neOp.OID)
	}
	// Back-patched onto the other side.
	if neOp.NegatorOID != eqOp.OID {
		t.Errorf("!==.NegatorOID = %d, want back-patched %d", neOp.NegatorOID, eqOp.OID)
	}

	// No-op restatement of the same negator succeeds.
	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (NEGATOR = public.!==)`); err != nil {
		t.Errorf("restating same NEGATOR should succeed, got: %v", err)
	}

	// Changing to a different negator is rejected.
	if err := runDDL(t, ctx, `CREATE OPERATOR public.<<>> (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR <<>>: %v", err)
	}
	err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (NEGATOR = public.<<>>)`)
	if err == nil || !strings.Contains(err.Error(), `cannot be changed if it has already been set`) {
		t.Fatalf("error = %v, want 'cannot be changed if it has already been set'", err)
	}

	// Self-negation is always rejected, even via ALTER.
	err = runDDL(t, ctx, `ALTER OPERATOR public.<<>> (int4, int4) SET (NEGATOR = public.<<>>)`)
	if err == nil || !strings.Contains(err.Error(), "cannot be its own negator") {
		t.Fatalf("error = %v, want 'cannot be its own negator'", err)
	}
}

// TestAlterOperatorSetMergesHashesOnceOnly mirrors the commutator/negator
// once-only rule for the MERGES/HASHES flags: turning one on that was off is
// fine, restating the same value is a no-op, but turning one off that was on
// is rejected.
func TestAlterOperatorSetMergesHashesOnceOnly(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.=== (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	op, _ := im.LookupUserOperator("public", "===", "int4", "int4")

	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (MERGES, HASHES)`); err != nil {
		t.Fatalf("ALTER OPERATOR SET MERGES,HASHES: %v", err)
	}
	if !op.CanMerge || !op.CanHash {
		t.Fatalf("CanMerge=%v CanHash=%v, want both true", op.CanMerge, op.CanHash)
	}

	if err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (MERGES = true)`); err != nil {
		t.Errorf("restating MERGES=true should succeed, got: %v", err)
	}

	err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (HASHES = false)`)
	if err == nil || !strings.Contains(err.Error(), `cannot be changed if it has already been set`) {
		t.Fatalf("error = %v, want 'cannot be changed if it has already been set'", err)
	}
}

// TestAlterOperatorSetImmutableAndMissing verifies LEFTARG/RIGHTARG/FUNCTION/
// PROCEDURE are already rejected at parse time (tested in the parser suite),
// and that ALTER OPERATOR on a non-existent operator raises 42883.
func TestAlterOperatorSetMissingOperator(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `ALTER OPERATOR public.=== (int4, int4) SET (RESTRICT = eqsel)`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42883" {
		t.Fatalf("error = %v, want ExecError{Code: 42883}", err)
	}
}

// pgOpfamilyVirtualRows invokes pg_opfamily's VirtualRows function through
// the catalog table registry, mirroring how pg_dump's getOpfamilies reads it.
func pgOpfamilyVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_opfamily"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_opfamily virtual table/VirtualRows not found")
	}
	// The view leads with the PG 18.3 initdb rows (M0149-0001h1a20);
	// these tests inspect the user rows that follow.
	rows := tbl.VirtualRows()
	seed := catalog.SeedPgOpfamilyRowCount()
	if len(rows) < seed {
		t.Fatalf("pg_opfamily has %d rows, fewer than the %d seeded", len(rows), seed)
	}
	return rows[seed:]
}

// TestCreateOperatorFamily verifies CREATE OPERATOR FAMILY registers a
// catalog.UserOperatorFamily resolving the USING method to its pg_am OID and
// the schema to its namespace OID, and that it surfaces through
// pg_opfamily.VirtualRows (pg_dump's getOpfamilies/dumpOpfamily). DU-002
// slice 408.
func TestCreateOperatorFamily(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	rows := pgOpfamilyVirtualRows(t, im)
	if len(rows) != 1 {
		t.Fatalf("VirtualRows = %d rows, want 1: %v", len(rows), rows)
	}
	row := rows[0]
	if row[1] != "403" { // opfmethod: btree
		t.Errorf("opfmethod = %q, want 403 (btree)", row[1])
	}
	if row[2] != "op_family" { // opfname
		t.Errorf("opfname = %q, want op_family", row[2])
	}
}

// TestCreateOperatorFamilyIdempotent verifies re-registering the same
// (schema, name, method) reuses the same OID (mirrors RegisterUserOperator's
// idempotency), so re-running the CREATE (e.g. IF NOT EXISTS-style retries at
// a higher layer) does not mint a second pg_opfamily row. DU-002 slice 408.
func TestCreateOperatorFamilyIdempotent(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("first CREATE OPERATOR FAMILY: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	first := im.ListUserOperatorFamilies()[0]
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("second CREATE OPERATOR FAMILY: %v", err)
	}
	fams := im.ListUserOperatorFamilies()
	if len(fams) != 1 {
		t.Fatalf("ListUserOperatorFamilies = %d entries, want 1: %v", len(fams), fams)
	}
	if fams[0].OID != first.OID {
		t.Errorf("OID changed across idempotent re-CREATE: %d -> %d", first.OID, fams[0].OID)
	}
}

// TestCreateOperatorFamilyUnknownMethod verifies an unrecognized USING method
// raises 42704 "access method ... does not exist", mirroring PG's
// get_index_am_oid(amname, false) check in CreateOpFamily (opfamilycmds.c).
// DU-002 slice 408.
func TestCreateOperatorFamilyUnknownMethod(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING bogus_am`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}

// pgOpclassVirtualRows fetches the current pg_opclass virtual view rows,
// mirroring pgOpfamilyVirtualRows above. DU-002 (M0119-0004).
func pgOpclassVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_opclass"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_opclass virtual table/VirtualRows not found")
	}
	// The view leads with the PG 18.3 initdb rows (M0149-0001h1a20);
	// these tests inspect the user rows that follow.
	rows := tbl.VirtualRows()
	seed := catalog.SeedPgOpclassRowCount()
	if len(rows) < seed {
		t.Fatalf("pg_opclass has %d rows, fewer than the %d seeded", len(rows), seed)
	}
	return rows[seed:]
}

// TestCreateOperatorClassPopulatesOpclassRow verifies CREATE OPERATOR CLASS
// FOR TYPE t USING method FAMILY family AS STORAGE t2 populates a full
// pg_opclass row (opcmethod/opcname/opcnamespace/opcowner/opcfamily/
// opcintype/opcdefault/opckeytype), the DU-002 (M0119-0004) op_class_empty
// slice: no OPERATOR/FUNCTION members, so no pg_amop/pg_amproc store is
// needed to round-trip this shape through pg_dump.
func TestCreateOperatorClassPopulatesOpclassRow(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class_empty FOR TYPE bigint USING btree FAMILY public.op_family AS STORAGE bigint`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	if len(famRows) != 1 {
		t.Fatalf("pg_opfamily VirtualRows = %d rows, want 1: %v", len(famRows), famRows)
	}
	famOID := famRows[0][0]

	classRows := pgOpclassVirtualRows(t, im)
	if len(classRows) != 1 {
		t.Fatalf("pg_opclass VirtualRows = %d rows, want 1: %v", len(classRows), classRows)
	}
	row := classRows[0]
	// oid, opcmethod, opcname, opcnamespace, opcowner, opcfamily, opcintype, opcdefault, opckeytype
	if row[1] != "403" { // opcmethod: btree
		t.Errorf("opcmethod = %q, want 403 (btree)", row[1])
	}
	if row[2] != "op_class_empty" { // opcname
		t.Errorf("opcname = %q, want op_class_empty", row[2])
	}
	if row[5] != famOID { // opcfamily must resolve to the explicit FAMILY clause's OID
		t.Errorf("opcfamily = %q, want %q (public.op_family's OID)", row[5], famOID)
	}
	if row[6] != "20" { // opcintype: bigint (int8) OID
		t.Errorf("opcintype = %q, want 20 (bigint)", row[6])
	}
	if row[7] != "f" { // opcdefault: DEFAULT not specified
		t.Errorf("opcdefault = %q, want f", row[7])
	}
	// opckeytype: a STORAGE clause matching the class's own FOR TYPE is
	// redundant and PG resets it to InvalidOid (opclasscmds.c DefineOpClass
	// "if (storageoid == typeoid) storageoid = InvalidOid") — confirmed via
	// a live-PG-18.3 diff (M0119-0004 (DU-002) slice 413): pg_dump's own
	// "dummy STORAGE clause" client-side fallback (pg_dump.c, fired when
	// the AS-list would otherwise be empty) re-adds "STORAGE bigint;" to
	// the regenerated DDL text even though the catalog row itself is 0, so
	// this doesn't change op_class_empty's dump output.
	if row[8] != "0" {
		t.Errorf("opckeytype = %q, want 0 (InvalidOid: STORAGE bigint == FOR TYPE bigint)", row[8])
	}
}

// TestCreateOperatorClassAutoCreatesFamily verifies that omitting the
// explicit FAMILY clause auto-creates an anonymous family sharing the
// class's own name (PG's DefineOpClass, opclasscmds.c) — opcfamily is
// NOT NULL, so every opclass needs a valid family even when the user never
// wrote CREATE OPERATOR FAMILY. DU-002 (M0119-0004).
func TestCreateOperatorClassAutoCreatesFamily(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class_custom FOR TYPE int4 USING btree AS STORAGE int4`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	if len(famRows) != 1 {
		t.Fatalf("pg_opfamily VirtualRows = %d rows, want 1 (auto-created): %v", len(famRows), famRows)
	}
	if famRows[0][2] != "op_class_custom" {
		t.Errorf("auto-created opfname = %q, want op_class_custom (same name as the class)", famRows[0][2])
	}

	classRows := pgOpclassVirtualRows(t, im)
	if len(classRows) != 1 {
		t.Fatalf("pg_opclass VirtualRows = %d rows, want 1: %v", len(classRows), classRows)
	}
	if classRows[0][5] != famRows[0][0] { // opcfamily must point at the auto-created family's OID
		t.Errorf("opcfamily = %q, want %q (auto-created family OID)", classRows[0][5], famRows[0][0])
	}
}

// TestCreateOperatorClassUnknownFamily verifies an explicit FAMILY clause
// naming a family that was never CREATEd raises 42704, mirroring
// opfamilycmds.c's own "operator family ... does not exist" check.
// DU-002 (M0119-0004).
func TestCreateOperatorClassUnknownFamily(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class_empty FOR TYPE bigint USING btree FAMILY public.no_such_family AS STORAGE bigint`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}

func pgAmopVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_amop"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_amop virtual table/VirtualRows not found")
	}
	// The view leads with the PG 18.3 initdb rows (M0149-0001h1a20);
	// these tests inspect the user rows that follow.
	rows := tbl.VirtualRows()
	seed := catalog.SeedPgAmopRowCount()
	if len(rows) < seed {
		t.Fatalf("pg_amop has %d rows, fewer than the %d seeded", len(rows), seed)
	}
	return rows[seed:]
}

func pgAmprocVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_amproc"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_amproc virtual table/VirtualRows not found")
	}
	// The view leads with the PG 18.3 initdb rows (M0149-0001h1a20);
	// these tests inspect the user rows that follow.
	rows := tbl.VirtualRows()
	seed := catalog.SeedPgAmprocRowCount()
	if len(rows) < seed {
		t.Fatalf("pg_amproc has %d rows, fewer than the %d seeded", len(rows), seed)
	}
	return rows[seed:]
}

func pgDependVirtualRows(t *testing.T, im *catalog.InMemory) [][]string {
	t.Helper()
	tbl, ok := im.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_depend"})
	if !ok || tbl.VirtualRows == nil {
		t.Fatal("pg_catalog.pg_depend virtual table/VirtualRows not found")
	}
	return tbl.VirtualRows()
}

// TestCreateOperatorClassMembersPopulateAmopAmproc verifies a CREATE
// OPERATOR CLASS AS-list OPERATOR/FUNCTION entry naming a resolvable
// (user-defined operator / curated-builtin function) reference populates a
// real pg_amop/pg_amproc row plus the two pg_depend rows dumpOpclass's own
// query needs (classid=pg_amop/pg_amproc → refclassid=pg_operator/pg_proc,
// deptype NORMAL; classid=pg_amop/pg_amproc → refclassid=pg_opclass,
// deptype INTERNAL), closing the slice-409 ledger row's member-store resume
// point. DU-002 (M0119-0004) slice 411.
func TestCreateOperatorClassMembersPopulateAmopAmproc(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING btree FAMILY public.op_family AS
		OPERATOR 1 ~=~ (int4, int4),
		FUNCTION 1 int4eq(int4, int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	classRows := pgOpclassVirtualRows(t, im)
	if len(famRows) != 1 || len(classRows) != 1 {
		t.Fatalf("fam/class rows = %d/%d, want 1/1", len(famRows), len(classRows))
	}
	famOID, classOID := famRows[0][0], classRows[0][0]

	op, ok := im.LookupUserOperator("public", "~=~", "int4", "int4")
	if !ok {
		t.Fatal("~=~ not registered")
	}

	amopRows := pgAmopVirtualRows(t, im)
	if len(amopRows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %d rows, want 1: %v", len(amopRows), amopRows)
	}
	// oid, amopfamily, amoplefttype, amoprighttype, amopstrategy, amoppurpose, amopopr, amopmethod, amopsortfamily
	amop := amopRows[0]
	if amop[1] != famOID {
		t.Errorf("amopfamily = %q, want %q", amop[1], famOID)
	}
	if amop[2] != "23" || amop[3] != "23" { // int4 OID
		t.Errorf("amoplefttype/amoprighttype = %q/%q, want 23/23", amop[2], amop[3])
	}
	if amop[4] != "1" {
		t.Errorf("amopstrategy = %q, want 1", amop[4])
	}
	if amop[5] != "s" {
		t.Errorf("amoppurpose = %q, want s", amop[5])
	}
	if amop[6] != strconv.FormatUint(uint64(op.OID), 10) {
		t.Errorf("amopopr = %q, want %q (~=~'s OID)", amop[6], strconv.FormatUint(uint64(op.OID), 10))
	}
	if amop[7] != "403" { // btree
		t.Errorf("amopmethod = %q, want 403 (btree)", amop[7])
	}

	amprocRows := pgAmprocVirtualRows(t, im)
	if len(amprocRows) != 1 {
		t.Fatalf("pg_amproc VirtualRows = %d rows, want 1: %v", len(amprocRows), amprocRows)
	}
	// oid, amprocfamily, amproclefttype, amprocrighttype, amprocnum, amproc
	amproc := amprocRows[0]
	if amproc[1] != famOID {
		t.Errorf("amprocfamily = %q, want %q", amproc[1], famOID)
	}
	if amproc[4] != "1" {
		t.Errorf("amprocnum = %q, want 1", amproc[4])
	}
	if amproc[5] != "65" { // int4eq's curated builtin OID
		t.Errorf("amproc = %q, want 65 (int4eq)", amproc[5])
	}

	// pg_depend: amop → operator (NORMAL) + amop → opclass (INTERNAL);
	// amproc → proc (NORMAL) + amproc → opclass (INTERNAL). DU-002 slice 411.
	dependRows := pgDependVirtualRows(t, im)
	want := map[string]bool{
		"2602|" + amop[0] + "|2617|" + strconv.FormatUint(uint64(op.OID), 10) + "|n": false,
		"2602|" + amop[0] + "|2616|" + classOID + "|i":                               false,
		"2603|" + amproc[0] + "|1255|65|n":                                           false,
		"2603|" + amproc[0] + "|2616|" + classOID + "|i":                             false,
	}
	for _, r := range dependRows {
		key := r[0] + "|" + r[1] + "|" + r[3] + "|" + r[4] + "|" + r[6]
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for k, found := range want {
		if !found {
			t.Errorf("missing expected pg_depend row %q; got %v", k, dependRows)
		}
	}
}

// TestCreateOperatorClassMemberUnresolvableBuiltinDropped documents the
// slice-411 scope boundary: an OPERATOR entry naming an unknown operator is
// silently dropped rather than raising an error, matching the pre-slice-411
// behavior for every AS-list entry. DU-002 (M0119-0004) slice 411.
func TestCreateOperatorClassMemberUnresolvableBuiltinDropped(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING btree AS OPERATOR 1 ===`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	if rows := pgAmopVirtualRows(t, im); len(rows) != 0 {
		t.Fatalf("pg_amop VirtualRows = %v, want empty (unknown operator)", rows)
	}
}

// TestCreateOperatorClassMembersResolveBuiltinOperators ports the upstream
// pg_dump TAP fixture (postgres/src/bin/pg_dump/t/002_pg_dump.pl
// 'CREATE OPERATOR CLASS dump_test.op_class') verbatim (schema renamed to
// public): a bigint btree opclass whose AS-list OPERATOR entries name real
// built-in operators (<, <=, =, >=, > over int8), not user-defined ones.
// This is the case TestCreateOperatorClassMemberUnresolvableBuiltinDropped
// documents as out of scope for slice 411 — now resolvable via the curated
// builtin-operator catalog (catalog.LookupBuiltinOperator). FUNCTION 2
// btint8sortsupport(internal) / FUNCTION 4 btequalimage(oid) are
// deliberately NOT curated in builtinProcsByName, so those two members stay
// silently dropped — matching real PG's own dump output for this exact
// fixture, which likewise omits them ("it's correct that btint8sortsupport
// and btequalimage are NOT included here (they're optional support
// functions)", pg_dump.c t/002_pg_dump.pl). M0119-0004 (DU-002) slice 413.
func TestCreateOperatorClassMembersResolveBuiltinOperators(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE bigint USING btree FAMILY public.op_family AS
		STORAGE bigint,
		OPERATOR 1 <(bigint,bigint),
		OPERATOR 2 <=(bigint,bigint),
		OPERATOR 3 =(bigint,bigint),
		OPERATOR 4 >=(bigint,bigint),
		OPERATOR 5 >(bigint,bigint),
		FUNCTION 1 btint8cmp(bigint,bigint),
		FUNCTION 2 btint8sortsupport(internal),
		FUNCTION 4 btequalimage(oid)`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	if len(famRows) != 1 {
		t.Fatalf("pg_opfamily VirtualRows = %d rows, want 1", len(famRows))
	}
	famOID := famRows[0][0]

	amopRows := pgAmopVirtualRows(t, im)
	if len(amopRows) != 5 {
		t.Fatalf("pg_amop VirtualRows = %d rows, want 5 (< <= = >= >): %v", len(amopRows), amopRows)
	}
	wantByStrategy := map[string]struct{ oid, name string }{
		"1": {"412", "<"}, "2": {"414", "<="}, "3": {"410", "="},
		"4": {"415", ">="}, "5": {"413", ">"},
	}
	for _, row := range amopRows {
		// oid, amopfamily, amoplefttype, amoprighttype, amopstrategy, amoppurpose, amopopr, amopmethod, amopsortfamily
		want, ok := wantByStrategy[row[4]]
		if !ok {
			t.Fatalf("unexpected amopstrategy %q in row %v", row[4], row)
		}
		if row[1] != famOID {
			t.Errorf("amopfamily = %q, want %q", row[1], famOID)
		}
		if row[2] != "20" || row[3] != "20" { // int8 (bigint) OID
			t.Errorf("amoplefttype/amoprighttype = %q/%q, want 20/20", row[2], row[3])
		}
		if row[6] != want.oid {
			t.Errorf("amopopr for strategy %s = %q, want %q (builtin %q)", row[4], row[6], want.oid, want.name)
		}
		if row[7] != "403" { // btree
			t.Errorf("amopmethod = %q, want 403 (btree)", row[7])
		}
		if bop, found := catalog.LookupBuiltinOperatorByOID(mustParseUint(t, row[6])); !found || bop.Name != want.name {
			t.Errorf("LookupBuiltinOperatorByOID(%s) = %+v/%v, want name %q", row[6], bop, found, want.name)
		}
	}

	// All three FUNCTION entries resolve, as in PG: btint8cmp for (bigint,
	// bigint) from its arguments, btint8sortsupport / btequalimage for the
	// class's input type (assignProcTypes' default rule). pg_dump lists only
	// FUNCTION 1 under the class because btadjustmembers makes 2 and 4 loose
	// family members (M0110-0001t).
	amprocRows := pgAmprocVirtualRows(t, im)
	if len(amprocRows) != 3 {
		t.Fatalf("pg_amproc VirtualRows = %d rows, want 3: %v", len(amprocRows), amprocRows)
	}
	wantProc := map[string]string{"1": "842", "2": "3131", "4": "5051"} // btint8cmp, btint8sortsupport, btequalimage
	for _, amproc := range amprocRows {
		if amproc[2] != "20" || amproc[3] != "20" {
			t.Errorf("amproclefttype/amprocrighttype = %q/%q, want 20/20: %v", amproc[2], amproc[3], amproc)
		}
		if amproc[5] != wantProc[amproc[4]] {
			t.Errorf("amproc for amprocnum %s = %q, want %q", amproc[4], amproc[5], wantProc[amproc[4]])
		}
	}

	// regoperator rendering (dumpOpclass's amopopr::pg_catalog.regoperator
	// cast): a builtin operator resolves via RegoperatorNameAndSchema's new
	// builtin fallback and is schema "pg_catalog" (never qualified in
	// output, since pg_catalog is always implicitly searched — mirrors the
	// bare "btint4cmp(integer,integer)" case in
	// TestRegprocedureRegoperatorSchemaQualification).
	schema, sig, ok := im.RegoperatorNameAndSchema(412)
	if !ok || schema != "pg_catalog" || sig != "<(bigint,bigint)" {
		t.Errorf("RegoperatorNameAndSchema(412) = (%q,%q,%v), want (pg_catalog,\"<(bigint,bigint)\",true)", schema, sig, ok)
	}
}

func mustParseUint(t *testing.T, s string) uint32 {
	t.Helper()
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		t.Fatalf("ParseUint(%q): %v", s, err)
	}
	return uint32(n)
}

// TestDropOperatorClassRemovesMembers verifies DROP OPERATOR CLASS cascades
// to remove its pg_amop/pg_amproc member rows, so a create-then-drop-then-
// dump sequence doesn't leave ghost members behind (mirrors the existing
// pg_opclass-row cleanup this DROP path already did). DU-002 (M0119-0004)
// slice 411.
func TestDropOperatorClassRemovesMembers(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING btree AS OPERATOR 1 ~=~ (int4, int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	if rows := pgAmopVirtualRows(t, im); len(rows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %v, want 1 row before DROP", rows)
	}
	if err := runDDL(t, ctx, `DROP OPERATOR CLASS public.op_class USING btree`); err != nil {
		t.Fatalf("DROP OPERATOR CLASS: %v", err)
	}
	if rows := pgAmopVirtualRows(t, im); len(rows) != 0 {
		t.Fatalf("pg_amop VirtualRows = %v, want empty after DROP OPERATOR CLASS", rows)
	}
}

// TestDropOperatorFamilyRemovesFamily verifies DROP OPERATOR FAMILY on a
// bare family (created via CREATE OPERATOR FAMILY, no AS list, no class)
// actually removes it from the registry, purges any loose ALTER OPERATOR
// FAMILY ... ADD member rows it owns, and re-DROPping the same name errors
// 42704 — closing the loop #69 ledger row's discovery that the combined
// execDropCompat "operator class"/"operator family" arm only ever touched
// the legacy opClassSchemas map (keyed by operator *class* name), so a bare
// family was never removed from userOperatorFamilies. DU-002
// (M0119-0004/M0110-0001).
func TestDropOperatorFamilyRemovesFamily(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD
		OPERATOR 3 ~=~ (int4, int4)`); err != nil {
		t.Fatalf("ALTER OPERATOR FAMILY ADD: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	if rows := pgOpfamilyVirtualRows(t, im); len(rows) != 1 {
		t.Fatalf("pg_opfamily VirtualRows = %v, want 1 row before DROP", rows)
	}
	if rows := pgAmopVirtualRows(t, im); len(rows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %v, want 1 row before DROP", rows)
	}

	if err := runDDL(t, ctx, `DROP OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("DROP OPERATOR FAMILY: %v", err)
	}
	if rows := pgOpfamilyVirtualRows(t, im); len(rows) != 0 {
		t.Fatalf("pg_opfamily VirtualRows = %v, want empty after DROP OPERATOR FAMILY", rows)
	}
	if rows := pgAmopVirtualRows(t, im); len(rows) != 0 {
		t.Fatalf("pg_amop VirtualRows = %v, want empty after DROP OPERATOR FAMILY", rows)
	}
	if _, ok := im.LookupUserOperatorFamily("public", "op_family", catalog.AccessMethodOIDByName("btree")); ok {
		t.Error("op_family still resolves via LookupUserOperatorFamily after DROP OPERATOR FAMILY")
	}

	err := runDDL(t, ctx, `DROP OPERATOR FAMILY public.op_family USING btree`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("re-DROP error = %v, want ExecError{Code: 42704}", err)
	}
}

// TestCreateOperatorClassForOrderBySortFamily verifies an OPERATOR ... FOR
// ORDER BY family entry resolves the sort family (against the btree access
// method regardless of the class's own method — opclasscmds.c:
// "get_opfamily_oid(BTREE_AM_OID, item->order_family, false)"), sets
// amoppurpose to AMOP_ORDER ('o') instead of the default AMOP_SEARCH ('s'),
// records amopsortfamily as the SORT family's own OID (distinct from the
// class's own containing family), and adds the extra NORMAL pg_depend row on
// the sort family (storeOperators, opclasscmds.c: "A search operator also
// needs a dep on the referenced opfamily"). The class itself must use gist
// (or spgist) — real PG's amcanorderbyop check (verified live against PG
// 18.3: plain btree rejects FOR ORDER BY with "access method \"btree\" does
// not support ordering operators"; gist accepts it). Closes the loop #37/#39
// ledger rows' "FOR ORDER BY sort-family resolution" deferral. DU-002
// (M0119-0004) slice 414.
func TestCreateOperatorClassForOrderBySortFamily(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING gist`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY op_family: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.sort_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY sort_family: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING gist FAMILY public.op_family AS
		OPERATOR 1 ~=~ (int4, int4) FOR ORDER BY public.sort_family`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	if len(famRows) != 2 {
		t.Fatalf("pg_opfamily rows = %d, want 2 (op_family, sort_family)", len(famRows))
	}
	gistOID := catalog.AccessMethodOIDByName("gist")
	btreeOID := catalog.AccessMethodOIDByName("btree")
	opFam, ok := im.LookupUserOperatorFamily("public", "op_family", gistOID)
	if !ok {
		t.Fatal("op_family not registered")
	}
	sortFam, ok := im.LookupUserOperatorFamily("public", "sort_family", btreeOID)
	if !ok {
		t.Fatal("sort_family not registered")
	}
	if opFam.OID == sortFam.OID {
		t.Fatalf("op_family and sort_family OIDs collided: %d", opFam.OID)
	}

	amopRows := pgAmopVirtualRows(t, im)
	if len(amopRows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %d rows, want 1: %v", len(amopRows), amopRows)
	}
	// oid, amopfamily, amoplefttype, amoprighttype, amopstrategy, amoppurpose, amopopr, amopmethod, amopsortfamily
	amop := amopRows[0]
	if amop[1] != strconv.FormatUint(uint64(opFam.OID), 10) {
		t.Errorf("amopfamily = %q, want %q (op_family, NOT sort_family)", amop[1], strconv.FormatUint(uint64(opFam.OID), 10))
	}
	if amop[5] != "o" {
		t.Errorf("amoppurpose = %q, want \"o\" (AMOP_ORDER)", amop[5])
	}
	if amop[8] != strconv.FormatUint(uint64(sortFam.OID), 10) {
		t.Errorf("amopsortfamily = %q, want %q (sort_family's OID)", amop[8], strconv.FormatUint(uint64(sortFam.OID), 10))
	}

	// AUTO ('a'), not NORMAL ('n'): gistadjustmembers (gistvalidate.c) forces
	// EVERY operator member of a GiST opfamily to a soft dependency
	// regardless of class-attribution — corrected alongside the
	// amForcesSoftOperatorDependency fix (DU-002 (M0119-0004)); this
	// assertion previously (incorrectly) expected "n", matching goopg's
	// pre-fix class-attributed-is-always-hard default.
	dependRows := pgDependVirtualRows(t, im)
	wantKey := "2602|" + amop[0] + "|2753|" + strconv.FormatUint(uint64(sortFam.OID), 10) + "|a"
	found := false
	for _, r := range dependRows {
		if r[0]+"|"+r[1]+"|"+r[3]+"|"+r[4]+"|"+r[6] == wantKey {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("missing expected pg_depend row on the sort family %q; got %v", wantKey, dependRows)
	}
}

// TestCreateOperatorClassForOrderByUnknownFamilyErrors mirrors
// TestCreateOperatorClassUnknownFamily's error shape for the sort-family
// case: get_opfamily_oid's own missing_ok=false ereport
// (ERRCODE_UNDEFINED_OBJECT). DU-002 (M0119-0004) slice 414.
func TestCreateOperatorClassForOrderByUnknownFamilyErrors(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING btree AS
		OPERATOR 1 ~=~ (int4, int4) FOR ORDER BY public.no_such_family`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}

// TestCreateOperatorClassForOrderByRejectsNonOrderingAM verifies a FOR ORDER
// BY entry on a class whose access method doesn't support ordering
// operators (amcanorderbyop=false — every in-tree AM except gist/spgist)
// errors 42P17 (ERRCODE_INVALID_OBJECT_DEFINITION), matching a live PG 18.3
// diff of `CREATE OPERATOR CLASS ... USING btree AS OPERATOR 1 ... FOR
// ORDER BY ...`: "access method \"btree\" does not support ordering
// operators". DU-002 (M0119-0004) slice 414.
func TestCreateOperatorClassForOrderByRejectsNonOrderingAM(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.sort_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY sort_family: %v", err)
	}
	err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.op_class FOR TYPE int4 USING btree AS
		OPERATOR 1 ~=~ (int4, int4) FOR ORDER BY public.sort_family`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42P17" {
		t.Fatalf("error = %v, want ExecError{Code: 42P17}", err)
	}
}

// TestCreateOperatorClassGistMembersGetSoftDependencies verifies the
// gistadjustmembers policy (gistvalidate.c): on a `USING gist` opclass, a
// class-attributed OPERATOR member's dependency is ALWAYS soft (AUTO on the
// opfamily), and a class-attributed FUNCTION member's dependency is soft
// UNLESS its amprocnum is one of GiST's required support procs
// (GIST_CONSISTENT/UNION/PENALTY/PICKSPLIT/EQUAL_PROC — here amprocnum 1 vs
// the optional amprocnum 3 / GIST_COMPRESS_PROC), even though the member is
// class-attributed like btree's own hard-by-default case (see
// TestCreateOperatorClassMembersPopulateAmopAmproc). Closes the loop #40
// ledger row's "per-AM amadjustmembers dependency-strength policy" resume
// point. DU-002 (M0119-0004).
func TestCreateOperatorClassGistMembersGetSoftDependencies(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.gist_family USING gist`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR CLASS public.gist_class FOR TYPE int4 USING gist FAMILY public.gist_family AS
		OPERATOR 1 ~=~ (int4, int4),
		FUNCTION 1 int4eq(int4, int4),
		FUNCTION 3 int4eq(int4, int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR CLASS: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	classRows := pgOpclassVirtualRows(t, im)
	if len(classRows) != 1 {
		t.Fatalf("pg_opclass rows = %d, want 1", len(classRows))
	}
	classOID := classRows[0][0]
	gistFam, ok := im.LookupUserOperatorFamily("public", "gist_family", catalog.AccessMethodOIDByName("gist"))
	if !ok {
		t.Fatal("gist_family not registered")
	}
	famOID := strconv.FormatUint(uint64(gistFam.OID), 10)

	amopRows := pgAmopVirtualRows(t, im)
	if len(amopRows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %d rows, want 1: %v", len(amopRows), amopRows)
	}
	amop := amopRows[0]

	amprocRows := pgAmprocVirtualRows(t, im)
	if len(amprocRows) != 2 {
		t.Fatalf("pg_amproc VirtualRows = %d rows, want 2: %v", len(amprocRows), amprocRows)
	}
	var requiredProc, optionalProc []string
	for _, r := range amprocRows {
		if r[4] == "1" {
			requiredProc = r
		} else if r[4] == "3" {
			optionalProc = r
		}
	}
	if requiredProc == nil || optionalProc == nil {
		t.Fatalf("expected amprocnum 1 and 3 rows, got %v", amprocRows)
	}

	dependRows := pgDependVirtualRows(t, im)
	want := map[string]bool{
		// OPERATOR member: always soft, even class-attributed.
		"2602|" + amop[0] + "|2753|" + famOID + "|a": false,
		// FUNCTION 1 (required support proc): still hard-on-class.
		"2603|" + requiredProc[0] + "|2616|" + classOID + "|i": false,
		// FUNCTION 3 (optional support proc): forced soft-on-family.
		"2603|" + optionalProc[0] + "|2753|" + famOID + "|a": false,
	}
	for _, r := range dependRows {
		key := r[0] + "|" + r[1] + "|" + r[3] + "|" + r[4] + "|" + r[6]
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for k, found := range want {
		if !found {
			t.Errorf("missing expected pg_depend row %q; got %v", k, dependRows)
		}
	}
	// The class-or-family edge for the required FUNCTION 1 member must NOT
	// also carry an AUTO/opfamily row (it should be hard-on-class only).
	badKey := "2603|" + requiredProc[0] + "|2753|" + famOID + "|a"
	for _, r := range dependRows {
		key := r[0] + "|" + r[1] + "|" + r[3] + "|" + r[4] + "|" + r[6]
		if key == badKey {
			t.Errorf("required FUNCTION 1 unexpectedly got a soft family dependency: %v", r)
		}
	}
}

// TestAlterOperatorFamilyAddRegistersLooseMembers verifies ALTER OPERATOR
// FAMILY ... ADD registers OPERATOR/FUNCTION entries as "loose" pg_amop/
// pg_amproc members (ClassOID == 0, no owning opclass) whose pg_depend rows
// are AUTO ('a') on the operator/function AND AUTO on the family itself
// (refclassid=pg_opfamily, refobjid=the family's own OID) — the opposite of
// a CREATE OPERATOR CLASS AS-list member's hard NORMAL+INTERNAL pair.
// Mirrors opclasscmds.c storeOperators/storeProcedures' isAdd branch
// ("Historically, ALTER ADD has created soft dependencies"). DU-002
// (M0119-0004), ALTER OPERATOR FAMILY ADD slice.
func TestAlterOperatorFamilyAddRegistersLooseMembers(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD
		OPERATOR 3 ~=~ (int4, int4),
		FUNCTION 1 (int4, int4) int4eq(int4, int4)`); err != nil {
		t.Fatalf("ALTER OPERATOR FAMILY ADD: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)

	famRows := pgOpfamilyVirtualRows(t, im)
	if len(famRows) != 1 {
		t.Fatalf("pg_opfamily VirtualRows = %d rows, want 1", len(famRows))
	}
	famOID := famRows[0][0]

	amopRows := pgAmopVirtualRows(t, im)
	if len(amopRows) != 1 {
		t.Fatalf("pg_amop VirtualRows = %d rows, want 1: %v", len(amopRows), amopRows)
	}
	amop := amopRows[0]
	if amop[1] != famOID || amop[4] != "3" {
		t.Errorf("amopfamily/amopstrategy = %q/%q, want %q/3", amop[1], amop[4], famOID)
	}

	amprocRows := pgAmprocVirtualRows(t, im)
	if len(amprocRows) != 1 {
		t.Fatalf("pg_amproc VirtualRows = %d rows, want 1: %v", len(amprocRows), amprocRows)
	}
	amproc := amprocRows[0]
	if amproc[1] != famOID || amproc[4] != "1" {
		t.Errorf("amprocfamily/amprocnum = %q/%q, want %q/1", amproc[1], amproc[4], famOID)
	}

	dependRows := pgDependVirtualRows(t, im)
	wantAuto := map[string]bool{
		"2602|" + amop[0] + "|2753|" + famOID + "|a":   false, // amop -> opfamily, AUTO
		"2603|" + amproc[0] + "|2753|" + famOID + "|a": false, // amproc -> opfamily, AUTO
	}
	for _, r := range dependRows {
		key := r[0] + "|" + r[1] + "|" + r[3] + "|" + r[4] + "|" + r[6]
		if _, ok := wantAuto[key]; ok {
			wantAuto[key] = true
		}
		// No row should point at pg_opclass (2616) for these loose members.
		if r[3] == "2616" && (r[0] == "2602" && r[1] == amop[0] || r[0] == "2603" && r[1] == amproc[0]) {
			t.Errorf("unexpected hard pg_opclass dependency for a loose member: %v", r)
		}
	}
	for k, found := range wantAuto {
		if !found {
			t.Errorf("missing expected AUTO pg_depend row %q; got %v", k, dependRows)
		}
	}
}

// TestAlterOperatorFamilyAddRequiresExplicitArgTypes verifies an OPERATOR
// entry with no (lefttype, righttype) pair raises the exact syntax error
// opclasscmds.c's AlterOpFamilyAdd itself raises at DDL-execution time
// ("operator argument types must be specified in ALTER OPERATOR FAMILY") —
// unlike CREATE OPERATOR CLASS's own AS list, which silently defaults them
// from the resolved operator's own signature.
func TestAlterOperatorFamilyAddRequiresExplicitArgTypes(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD OPERATOR 3 ~=~`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42601" {
		t.Fatalf("error = %v, want ExecError{Code: 42601}", err)
	}
}

// TestAlterOperatorFamilyAddDuplicateMemberErrors verifies re-adding the
// same (family, strategy, lefttype, righttype) triple raises
// ERRCODE_DUPLICATE_OBJECT (42710), mirroring storeOperators' own isAdd
// conflict check — a check CREATE OPERATOR CLASS's AS list does not perform.
func TestAlterOperatorFamilyAddDuplicateMemberErrors(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD OPERATOR 3 ~=~ (int4, int4)`); err != nil {
		t.Fatalf("first ALTER OPERATOR FAMILY ADD: %v", err)
	}
	err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD OPERATOR 3 ~=~ (int4, int4)`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42710" {
		t.Fatalf("error = %v, want ExecError{Code: 42710}", err)
	}
}

// TestAlterOperatorFamilyAddUnknownFamilyErrors verifies ALTER OPERATOR
// FAMILY on a non-existent family raises 42704, mirroring
// get_opfamily_oid's own missing_ok=false ereport.
func TestAlterOperatorFamilyAddUnknownFamilyErrors(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.no_such_family USING btree ADD OPERATOR 1 =(int4, int4)`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}

// TestAlterOperatorFamilyDropRemovesLooseMember verifies ALTER OPERATOR
// FAMILY ... DROP removes the matching pg_amop/pg_amproc row (identified
// purely by family+strategy/procnum+lefttype+righttype, no operator/
// function name in the DROP syntax) and, since dependVirtualRows recomputes
// pg_depend live from the same catalog slices RemoveAmOpMember/
// RemoveAmProcMember mutate, its AUTO pg_depend rows disappear along with
// it. Mirrors opclasscmds.c dropOperators/dropProcedures. DU-002
// (M0119-0004), ALTER OPERATOR FAMILY DROP slice.
func TestAlterOperatorFamilyDropRemovesLooseMember(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR public.~=~ (FUNCTION = int4eq, LEFTARG = int4, RIGHTARG = int4)`); err != nil {
		t.Fatalf("CREATE OPERATOR: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	if err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree ADD
		OPERATOR 3 ~=~ (int4, int4),
		FUNCTION 1 (int4, int4) int4eq(int4, int4)`); err != nil {
		t.Fatalf("ALTER OPERATOR FAMILY ADD: %v", err)
	}
	im := ctx.Catalog.(*catalog.InMemory)
	if len(pgAmopVirtualRows(t, im)) != 1 || len(pgAmprocVirtualRows(t, im)) != 1 {
		t.Fatalf("setup: expected 1 amop + 1 amproc row before DROP")
	}

	if err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree DROP
		OPERATOR 3 (int4, int4),
		FUNCTION 1 (int4, int4)`); err != nil {
		t.Fatalf("ALTER OPERATOR FAMILY DROP: %v", err)
	}

	if rows := pgAmopVirtualRows(t, im); len(rows) != 0 {
		t.Errorf("pg_amop VirtualRows = %v, want none after DROP", rows)
	}
	if rows := pgAmprocVirtualRows(t, im); len(rows) != 0 {
		t.Errorf("pg_amproc VirtualRows = %v, want none after DROP", rows)
	}
	for _, r := range pgDependVirtualRows(t, im) {
		if r[0] == "2602" || r[0] == "2603" {
			t.Errorf("dangling pg_amop/pg_amproc pg_depend row after DROP: %v", r)
		}
	}
}

// TestAlterOperatorFamilyDropMissingMemberErrors verifies dropping a
// (strategy, lefttype, righttype) triple that isn't a member of the family
// raises 42704, mirroring dropOperators'/dropProcedures' own
// !OidIsValid(amopid/amprocid) ereport.
func TestAlterOperatorFamilyDropMissingMemberErrors(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	if err := runDDL(t, ctx, `CREATE OPERATOR FAMILY public.op_family USING btree`); err != nil {
		t.Fatalf("CREATE OPERATOR FAMILY: %v", err)
	}
	err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.op_family USING btree DROP OPERATOR 1 (int4, int4)`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}

// TestAlterOperatorFamilyDropUnknownFamilyErrors verifies ALTER OPERATOR
// FAMILY ... DROP on a non-existent family raises 42704, mirroring
// get_opfamily_oid's own missing_ok=false ereport (same lookup ADD shares).
func TestAlterOperatorFamilyDropUnknownFamilyErrors(t *testing.T) {
	ctx := NewContext()
	ctx.Catalog = catalog.NewInMemory()
	err := runDDL(t, ctx, `ALTER OPERATOR FAMILY public.no_such_family USING btree DROP OPERATOR 1 (int4, int4)`)
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "42704" {
		t.Fatalf("error = %v, want ExecError{Code: 42704}", err)
	}
}
