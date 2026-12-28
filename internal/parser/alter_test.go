package parser

import (
	"errors"
	"strings"
	"testing"
)

// TestParseAlterTablePgbenchPrimaryKey: pgbench's exact strings for
// installing primary keys after the data load. This is the
// load-bearing shape that closes the pgbench -i DDL surface.
func TestParseAlterTablePgbenchPrimaryKey(t *testing.T) {
	cases := []string{
		"alter table pgbench_branches add primary key (bid)",
		"alter table pgbench_tellers add primary key (tid)",
		"alter table pgbench_accounts add primary key (aid)",
	}
	for _, in := range cases {
		stmts, err := Parse(in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", in, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", in, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAddPrimaryKey {
			t.Errorf("Parse(%q) actions=%+v", in, at.Actions)
		}
		if len(at.Actions[0].Columns) != 1 {
			t.Errorf("Parse(%q) columns=%+v", in, at.Actions[0].Columns)
		}
	}
}

// TestParseAlterTableNamedConstraint covers the explicit ADD
// CONSTRAINT name PRIMARY KEY (cols) form psql's \d output emits.
func TestParseAlterTableNamedConstraint(t *testing.T) {
	stmts, err := Parse("ALTER TABLE t ADD CONSTRAINT t_pkey PRIMARY KEY (a, b)")
	if err != nil {
		t.Fatal(err)
	}
	at := stmts[0].(*AlterTableStmt)
	if at.Actions[0].ConstraintName != "t_pkey" {
		t.Errorf("constraint name=%q", at.Actions[0].ConstraintName)
	}
	if len(at.Actions[0].Columns) != 2 {
		t.Errorf("cols=%+v", at.Actions[0].Columns)
	}
}

// TestParseAlterTableAddForeignKey pins HammerDB TPC-H's
// post-load FK pass: `ALTER TABLE … ADD CONSTRAINT name FOREIGN
// KEY (cols) REFERENCES other (cols) [NOT DEFERRABLE | DEFERRABLE]`.
// v0 records the shape but does not enforce.
func TestParseAlterTableAddForeignKey(t *testing.T) {
	cases := []struct {
		sql        string
		localCols  []string
		refTable   string
		refCols    []string
		deferrable bool
	}{
		{
			"ALTER TABLE LINEITEM ADD CONSTRAINT LINEITEM_PARTSUPP_FK FOREIGN KEY (L_PARTKEY, L_SUPPKEY) REFERENCES PARTSUPP(PS_PARTKEY, PS_SUPPKEY) NOT DEFERRABLE",
			[]string{"l_partkey", "l_suppkey"},
			"partsupp",
			[]string{"ps_partkey", "ps_suppkey"},
			false,
		},
		{
			"ALTER TABLE LINEITEM ADD CONSTRAINT LINEITEM_ORDER_FK FOREIGN KEY (L_ORDERKEY) REFERENCES ORDERS (O_ORDERKEY) DEFERRABLE",
			[]string{"l_orderkey"},
			"orders",
			[]string{"o_orderkey"},
			true,
		},
		{
			// Trailer omitted entirely.
			"ALTER TABLE x ADD FOREIGN KEY (a) REFERENCES y(b)",
			[]string{"a"},
			"y",
			[]string{"b"},
			false,
		},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.sql, err)
			continue
		}
		at := stmts[0].(*AlterTableStmt)
		act := at.Actions[0]
		if act.Kind != AlterTableAddForeignKey {
			t.Errorf("%q: kind=%v want AddForeignKey", tc.sql, act.Kind)
		}
		if act.RefTable.Name != tc.refTable {
			t.Errorf("%q: refTable=%q want %q", tc.sql, act.RefTable.Name, tc.refTable)
		}
		if len(act.Columns) != len(tc.localCols) {
			t.Errorf("%q: localCols=%+v want %+v", tc.sql, act.Columns, tc.localCols)
		}
		if len(act.RefColumns) != len(tc.refCols) {
			t.Errorf("%q: refCols=%+v want %+v", tc.sql, act.RefColumns, tc.refCols)
		}
		if act.Deferrable != tc.deferrable {
			t.Errorf("%q: deferrable=%v want %v", tc.sql, act.Deferrable, tc.deferrable)
		}
	}
}

// TestParseAlterTableAddColumn covers the simpler `ADD [COLUMN] coldef`
// form so ALTER TABLE isn't a one-trick.
func TestParseAlterTableAddColumn(t *testing.T) {
	stmts, err := Parse("ALTER TABLE IF EXISTS t ADD COLUMN extra int NOT NULL, ADD c2 char(8)")
	if err != nil {
		t.Fatal(err)
	}
	at := stmts[0].(*AlterTableStmt)
	if !at.IfExists {
		t.Error("IfExists not set")
	}
	if len(at.Actions) != 2 {
		t.Fatalf("actions=%+v", at.Actions)
	}
	if at.Actions[0].Kind != AlterTableAddColumn || at.Actions[0].Column.Name != "extra" || !at.Actions[0].Column.NotNull {
		t.Errorf("actions[0]=%+v", at.Actions[0])
	}
	if at.Actions[1].Column.Type.Name != "char" || at.Actions[1].Column.Type.Args[0] != 8 {
		t.Errorf("actions[1]=%+v", at.Actions[1])
	}
}

// TestParseAlterTableAddColumnIfNotExists covers `ADD COLUMN [IF NOT EXISTS]
// coldef` (M0134-0002 C2). The IF NOT EXISTS form must set IfExists=true so the
// executor emits PG's "already exists, skipping" NOTICE instead of 42701; the
// WITHOUT-clause form must leave IfExists=false.
func TestParseAlterTableAddColumnIfNotExists(t *testing.T) {
	cases := []struct {
		sql        string
		wantName   string
		wantExists bool
		wantN      int
	}{
		{"ALTER TABLE t ADD COLUMN IF NOT EXISTS c integer", "c", true, 1},
		{"ALTER TABLE t ADD IF NOT EXISTS c integer", "c", true, 1}, // opt_column omitted
		{"ALTER TABLE t ADD COLUMN c integer", "c", false, 1},
		{"ALTER TABLE t ADD COLUMN IF NOT EXISTS c2 integer, ADD COLUMN IF NOT EXISTS c3 integer", "c2", true, 2},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != tc.wantN {
			t.Fatalf("Parse(%q): actions=%+v want %d", tc.sql, at.Actions, tc.wantN)
		}
		for i, act := range at.Actions {
			if act.Kind != AlterTableAddColumn {
				t.Errorf("Parse(%q): actions[%d].Kind=%v want AlterTableAddColumn", tc.sql, i, act.Kind)
			}
		}
		if at.Actions[0].Column.Name != tc.wantName {
			t.Errorf("Parse(%q): Column.Name=%q want %q", tc.sql, at.Actions[0].Column.Name, tc.wantName)
		}
		if at.Actions[0].IfExists != tc.wantExists {
			t.Errorf("Parse(%q): IfExists=%v want %v", tc.sql, at.Actions[0].IfExists, tc.wantExists)
		}
	}
}

// TestParseAlterTableSyntaxErrors pins SyntaxError for canonical
// missing-piece cases.
func TestParseAlterTableSyntaxErrors(t *testing.T) {
	cases := []string{
		"ALTER",                           // missing TABLE
		"ALTER TABLE",                     // missing name
		"ALTER TABLE t",                   // missing action
		"ALTER TABLE t ADD",               // missing action body
		"ALTER TABLE t ADD CONSTRAINT",    // missing name
		"ALTER TABLE t ADD CONSTRAINT c",  // missing PRIMARY KEY
		"ALTER TABLE t ADD PRIMARY",       // missing KEY
		"ALTER TABLE t ADD PRIMARY KEY",   // missing column list
		"ALTER TABLE t ADD PRIMARY KEY (", // unclosed
	}
	for _, in := range cases {
		_, err := Parse(in)
		if err == nil {
			t.Errorf("Parse(%q) expected error", in)
			continue
		}
		if _, ok := err.(*SyntaxError); !ok {
			t.Errorf("Parse(%q) err type=%T", in, err)
		}
	}
}

// TestParseAlterTableDropConstraint verifies that DROP CONSTRAINT name [RESTRICT|CASCADE]
// is parsed into an AlterTableDropConstraint action. M0097-0036 / functional_deps.
func TestParseAlterTableDropConstraint(t *testing.T) {
	cases := []struct {
		sql            string
		wantConstraint string
		wantRestrict   bool
	}{
		{"ALTER TABLE articles DROP CONSTRAINT articles_pkey RESTRICT", "articles_pkey", true},
		{"ALTER TABLE articles DROP CONSTRAINT articles_pkey CASCADE", "articles_pkey", false},
		{"ALTER TABLE articles DROP CONSTRAINT articles_pkey", "articles_pkey", true}, // default = RESTRICT
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Errorf("Parse(%q) unexpected error: %v", tc.sql, err)
			continue
		}
		if len(stmts) != 1 {
			t.Errorf("Parse(%q): got %d stmts, want 1", tc.sql, len(stmts))
			continue
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Errorf("Parse(%q) got %T, want *AlterTableStmt", tc.sql, stmts[0])
			continue
		}
		if len(at.Actions) != 1 {
			t.Errorf("Parse(%q): got %d actions, want 1", tc.sql, len(at.Actions))
			continue
		}
		act := at.Actions[0]
		if act.Kind != AlterTableDropConstraint {
			t.Errorf("Parse(%q): Kind=%v, want AlterTableDropConstraint", tc.sql, act.Kind)
		}
		if act.ConstraintName != tc.wantConstraint {
			t.Errorf("Parse(%q): ConstraintName=%q, want %q", tc.sql, act.ConstraintName, tc.wantConstraint)
		}
		if act.Restrict != tc.wantRestrict {
			t.Errorf("Parse(%q): Restrict=%v, want %v", tc.sql, act.Restrict, tc.wantRestrict)
		}
	}
}

// TestParseAlterTableDropIfExists covers `DROP COLUMN [IF EXISTS] c` and
// `DROP CONSTRAINT [IF EXISTS] c` (M0134-0002 C2 slice 7). The IF EXISTS form
// must set IfExists=true so the executor emits PG's "does not exist, skipping"
// NOTICE instead of 42703/42704; the bare form must leave IfExists=false.
func TestParseAlterTableDropIfExists(t *testing.T) {
	cases := []struct {
		sql        string
		wantKind   AlterTableActionKind
		wantName   string
		wantExists bool
	}{
		{"ALTER TABLE t DROP COLUMN IF EXISTS c", AlterTableDropColumn, "c", true},
		{"ALTER TABLE t DROP COLUMN c", AlterTableDropColumn, "c", false},
		{"ALTER TABLE t DROP CONSTRAINT IF EXISTS c", AlterTableDropConstraint, "c", true},
		{"ALTER TABLE t DROP CONSTRAINT c", AlterTableDropConstraint, "c", false},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 {
			t.Fatalf("Parse(%q): actions=%+v want 1", tc.sql, at.Actions)
		}
		act := at.Actions[0]
		if act.Kind != tc.wantKind {
			t.Errorf("Parse(%q): Kind=%v want %v", tc.sql, act.Kind, tc.wantKind)
		}
		switch tc.wantKind {
		case AlterTableDropColumn:
			if act.ColumnName != tc.wantName {
				t.Errorf("Parse(%q): ColumnName=%q want %q", tc.sql, act.ColumnName, tc.wantName)
			}
		case AlterTableDropConstraint:
			if act.ConstraintName != tc.wantName {
				t.Errorf("Parse(%q): ConstraintName=%q want %q", tc.sql, act.ConstraintName, tc.wantName)
			}
		}
		if act.IfExists != tc.wantExists {
			t.Errorf("Parse(%q): IfExists=%v want %v", tc.sql, act.IfExists, tc.wantExists)
		}
	}
}

// TestParseAlterTableSetCompression covers `ALTER TABLE ... ALTER COLUMN c SET
// COMPRESSION <method>` (DU-002 slice 183). The method normalizes to pglz/lz4;
// `default` (and any unknown token) normalizes to "" so no SET COMPRESSION is
// dumped. The action records CompressionType + ColumnName for the executor.
func TestParseAlterTableSetCompression(t *testing.T) {
	for _, tc := range []struct {
		sql      string
		wantCol  string
		wantMeth string
	}{
		{"ALTER TABLE t ALTER COLUMN c SET COMPRESSION pglz", "c", "pglz"},
		{"ALTER TABLE t ALTER COLUMN c SET COMPRESSION lz4", "c", "lz4"},
		{"ALTER TABLE t ALTER COLUMN c SET COMPRESSION LZ4", "c", "lz4"},  // case-insensitive
		{"ALTER TABLE t ALTER COLUMN c SET COMPRESSION default", "c", ""}, // reset to default
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetCompression {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		if at.Actions[0].ColumnName != tc.wantCol {
			t.Errorf("Parse(%q): ColumnName=%q want %q", tc.sql, at.Actions[0].ColumnName, tc.wantCol)
		}
		if at.Actions[0].CompressionType != tc.wantMeth {
			t.Errorf("Parse(%q): CompressionType=%q want %q", tc.sql, at.Actions[0].CompressionType, tc.wantMeth)
		}
	}
}

// TestParseAlterTableSetWithoutOids covers `ALTER TABLE ... SET WITHOUT OIDS`
// (M0134-0002 C2 slice 12; alter_table.sql:1041). PG gram.y:2731-2738 maps it
// to AT_DropOids, whose ATExecCmd is a SILENT no-op (tablecmds.c:5528-5530) —
// goopg must parse it into the existing AlterTableNoOp action (also silent in
// execAlterTable), not die with `expected CLUSTER after SET WITHOUT`.
func TestParseAlterTableSetWithoutOids(t *testing.T) {
	stmts, err := Parse("ALTER TABLE atacc1 SET WITHOUT OIDS")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	at, ok := stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableNoOp {
		t.Fatalf("actions=%+v want one AlterTableNoOp", at.Actions)
	}

	// SET WITHOUT CLUSTER must still parse as its own kind, not be shadowed.
	stmts, err = Parse("ALTER TABLE t SET WITHOUT CLUSTER")
	if err != nil {
		t.Fatalf("Parse SET WITHOUT CLUSTER: %v", err)
	}
	at, _ = stmts[0].(*AlterTableStmt)
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetWithoutCluster {
		t.Fatalf("SET WITHOUT CLUSTER: actions=%+v", at.Actions)
	}
}

// TestParseAlterTableSetWithOids covers `ALTER TABLE ... SET WITH OIDS`
// (M0134-0002 C2 slice 12; alter_table.sql:1044). PG's gram.y has no
// alter_table_cmd production for it, so the generic bison error points at the
// WITH keyword (scanner_yyerror echoes the raw source token, scan.l:1234-1241)
// — uppercase in the regress input. goopg must emit `syntax error at or near
// "WITH"`, not `expected ADD or DROP (got set)`.
func TestParseAlterTableSetWithOids(t *testing.T) {
	_, err := Parse("ALTER TABLE atacc1 SET WITH OIDS")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), `"WITH"`) {
		t.Errorf("error %q does not contain %q", err.Error(), `"WITH"`)
	}
	var se *SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("err type=%T want *SyntaxError", err)
	}
	if se.Message != "WITH" {
		t.Errorf("SyntaxError.Message=%q want %q", se.Message, "WITH")
	}
}

// TestParseColumnConstraintDuplicateEnforced covers the duplicate `[NOT]
// ENFORCED` column-constraint path (M0134-0002 C2 slice 12; alter_table.sql:1211
// `add column y int check (x > 0) not enforced enforced`). PG's
// transformConstraintAttrs (parse_utilcmd.c:3999-4027) rejects any second
// ENFORCED-ish attribute with the bare `multiple ENFORCED/NOT ENFORCED clauses
// not allowed` (42601) — a DIFFERENT message from the table-level
// `conflicting constraint properties` (gram.y:6234) — so the goopg error must
// be a Raw SyntaxError carrying exactly that text.
func TestParseColumnConstraintDuplicateEnforced(t *testing.T) {
	cases := []struct {
		sql string
	}{
		{"alter table renameColumn add column y int check (x > 0) not enforced enforced"},
		{"alter table t add column y int check (x > 0) enforced enforced"},
		{"alter table t add column y int check (x > 0) enforced not enforced"},
		{"alter table t add column y int check (x > 0) not enforced not enforced"},
		{"alter table t add column y int constraint c check (x > 0) not enforced enforced"},
	}
	for _, tc := range cases {
		_, err := Parse(tc.sql)
		if err == nil {
			t.Errorf("Parse(%q): expected error", tc.sql)
			continue
		}
		if !strings.Contains(err.Error(), "multiple ENFORCED/NOT ENFORCED clauses not allowed") {
			t.Errorf("Parse(%q): error %q does not contain %q", tc.sql, err.Error(), "multiple ENFORCED/NOT ENFORCED clauses not allowed")
			continue
		}
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("Parse(%q): err type=%T want *SyntaxError", tc.sql, err)
			continue
		}
		if !se.Raw {
			t.Errorf("Parse(%q): SyntaxError.Raw=false, want true (bare PG message)", tc.sql)
		}
	}

	// A single [NOT] ENFORCED must NOT be flagged, and a trailing NOT NULL /
	// NOT VALID must not false-positive the dup check (NOT VALID is only a
	// valid trailer on ALTER TABLE ADD CHECK, not on an ADD COLUMN constraint).
	for _, ok := range []string{
		"alter table t add column y int check (x > 0) not enforced",
		"alter table t add column y int check (x > 0) enforced",
		"alter table t add column y int check (x > 0) not enforced not null",
		"alter table t add column y int check (x > 0) not null",
	} {
		if _, err := Parse(ok); err != nil {
			t.Errorf("Parse(%q): unexpected error %v", ok, err)
		}
	}
}

// TestParseAlterTableClusterOn covers `ALTER TABLE t CLUSTER ON idx` and
// `ALTER TABLE t SET WITHOUT CLUSTER` (DU-002 slice 321). The CLUSTER ON form is
// exactly what pg_dump emits for a clustered table, so goopg must accept it to
// restore its own dumps; SET WITHOUT CLUSTER clears the selection.
func TestParseAlterTableClusterOn(t *testing.T) {
	// CLUSTER ON idx — index name captured.
	stmts, err := Parse("ALTER TABLE t CLUSTER ON t_b_idx")
	if err != nil {
		t.Fatalf("Parse CLUSTER ON: %v", err)
	}
	at, ok := stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableClusterOn {
		t.Fatalf("CLUSTER ON: actions=%+v", at.Actions)
	}
	if at.Actions[0].ClusterIndexName != "t_b_idx" {
		t.Errorf("CLUSTER ON: ClusterIndexName=%q want %q", at.Actions[0].ClusterIndexName, "t_b_idx")
	}

	// SET WITHOUT CLUSTER — no index, distinct kind.
	stmts, err = Parse("ALTER TABLE t SET WITHOUT CLUSTER")
	if err != nil {
		t.Fatalf("Parse SET WITHOUT CLUSTER: %v", err)
	}
	at, ok = stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetWithoutCluster {
		t.Fatalf("SET WITHOUT CLUSTER: actions=%+v", at.Actions)
	}

	// SET (reloptions) must still parse as a reloptions action, not be shadowed
	// by the SET WITHOUT CLUSTER branch.
	stmts, err = Parse("ALTER TABLE t SET (fillfactor = 70)")
	if err != nil {
		t.Fatalf("Parse SET (reloptions): %v", err)
	}
	at, _ = stmts[0].(*AlterTableStmt)
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetReloptions {
		t.Fatalf("SET (reloptions): actions=%+v", at.Actions)
	}
}

// TestParseAlterTableRowSecurity covers `ALTER TABLE ... {ENABLE|DISABLE} ROW
// LEVEL SECURITY` and `... [NO] FORCE ROW LEVEL SECURITY` (DU-002 slice 322).
// Each must record a distinct action; ENABLE/DISABLE TRIGGER must still fall to
// the no-op trigger arm (EnableDisableTrigger), not be captured as an action.
func TestParseAlterTableRowSecurity(t *testing.T) {
	cases := []struct {
		sql  string
		kind AlterTableActionKind
	}{
		{"ALTER TABLE t ENABLE ROW LEVEL SECURITY", AlterTableEnableRowSecurity},
		{"ALTER TABLE t DISABLE ROW LEVEL SECURITY", AlterTableDisableRowSecurity},
		{"ALTER TABLE t FORCE ROW LEVEL SECURITY", AlterTableForceRowSecurity},
		{"ALTER TABLE t NO FORCE ROW LEVEL SECURITY", AlterTableNoForceRowSecurity},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse %q: %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("%q: got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != tc.kind {
			t.Fatalf("%q: actions=%+v want kind=%d", tc.sql, at.Actions, tc.kind)
		}
	}

	// ENABLE TRIGGER must still be the no-op trigger arm, not an RLS action.
	stmts, err := Parse("ALTER TABLE t ENABLE TRIGGER trg")
	if err != nil {
		t.Fatalf("Parse ENABLE TRIGGER: %v", err)
	}
	at, _ := stmts[0].(*AlterTableStmt)
	if len(at.Actions) != 0 {
		t.Fatalf("ENABLE TRIGGER: expected no actions, got %+v", at.Actions)
	}
	if !at.EnableDisableTrigger {
		t.Errorf("ENABLE TRIGGER: EnableDisableTrigger not set")
	}
}

// TestParseAlterTableEnableDisableRule covers `ALTER TABLE … {ENABLE|DISABLE}
// [REPLICA|ALWAYS] RULE name` (DU-002 slice 325). Each form records a single
// AlterTableEnableDisableRule action carrying the target rule name and the
// pg_rewrite.ev_enabled char. ENABLE/DISABLE TRIGGER must still fall to the
// no-op trigger arm, not be captured as a rule action.
func TestParseAlterTableEnableDisableRule(t *testing.T) {
	cases := []struct {
		sql   string
		name  string
		state byte
	}{
		{"ALTER TABLE t ENABLE RULE r", "r", 'O'},
		{"ALTER TABLE t DISABLE RULE r", "r", 'D'},
		{"ALTER TABLE t ENABLE REPLICA RULE r", "r", 'R'},
		{"ALTER TABLE t ENABLE ALWAYS RULE r", "r", 'A'},
		{`ALTER TABLE t DISABLE RULE "MyRule"`, "MyRule", 'D'},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse %q: %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("%q: got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableEnableDisableRule {
			t.Fatalf("%q: actions=%+v want one AlterTableEnableDisableRule", tc.sql, at.Actions)
		}
		if at.Actions[0].RuleName != tc.name {
			t.Errorf("%q: RuleName=%q want %q", tc.sql, at.Actions[0].RuleName, tc.name)
		}
		if at.Actions[0].RuleEnabledState != tc.state {
			t.Errorf("%q: RuleEnabledState=%q want %q", tc.sql, at.Actions[0].RuleEnabledState, tc.state)
		}
	}

	// DISABLE TRIGGER must still be the no-op trigger arm, not a rule action.
	stmts, err := Parse("ALTER TABLE t DISABLE TRIGGER trg")
	if err != nil {
		t.Fatalf("Parse DISABLE TRIGGER: %v", err)
	}
	at, _ := stmts[0].(*AlterTableStmt)
	if len(at.Actions) != 0 {
		t.Fatalf("DISABLE TRIGGER: expected no actions, got %+v", at.Actions)
	}
	if !at.EnableDisableTrigger {
		t.Errorf("DISABLE TRIGGER: EnableDisableTrigger not set")
	}
}

// TestParseAlterTableSetDropDefault covers `ALTER TABLE ... ALTER COLUMN c SET
// DEFAULT <expr>` and `... DROP DEFAULT` (DU-002 slice 269). SET DEFAULT records
// the parsed expression on DefaultExpr; DROP DEFAULT records the column with a
// nil DefaultExpr. Both previously fell through to the no-op consume.
func TestParseAlterTableSetDropDefault(t *testing.T) {
	// SET DEFAULT — expression must be captured.
	stmts, err := Parse("ALTER TABLE t ALTER COLUMN c SET DEFAULT 7")
	if err != nil {
		t.Fatalf("Parse SET DEFAULT: %v", err)
	}
	at, ok := stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetDefault {
		t.Fatalf("SET DEFAULT: actions=%+v", at.Actions)
	}
	if at.Actions[0].ColumnName != "c" {
		t.Errorf("SET DEFAULT: ColumnName=%q want %q", at.Actions[0].ColumnName, "c")
	}
	if at.Actions[0].DefaultExpr == nil {
		t.Errorf("SET DEFAULT: DefaultExpr is nil, want the parsed expression")
	}

	// DROP DEFAULT — no expression, action recorded with nil DefaultExpr.
	stmts, err = Parse("ALTER TABLE t ALTER COLUMN c DROP DEFAULT")
	if err != nil {
		t.Fatalf("Parse DROP DEFAULT: %v", err)
	}
	at, ok = stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableDropDefault {
		t.Fatalf("DROP DEFAULT: actions=%+v", at.Actions)
	}
	if at.Actions[0].ColumnName != "c" {
		t.Errorf("DROP DEFAULT: ColumnName=%q want %q", at.Actions[0].ColumnName, "c")
	}
	if at.Actions[0].DefaultExpr != nil {
		t.Errorf("DROP DEFAULT: DefaultExpr=%v want nil", at.Actions[0].DefaultExpr)
	}
}

// TestParseAlterTableSetDropNotNull covers `ALTER TABLE ... ALTER COLUMN c SET
// NOT NULL` and `... DROP NOT NULL` (DU-002 slice 270). Both previously fell
// through to the no-op consume; now they record a dedicated action kind so the
// executor can mutate pg_attribute.attnotnull and the contype='n' constraint.
func TestParseAlterTableSetDropNotNull(t *testing.T) {
	stmts, err := Parse("ALTER TABLE t ALTER COLUMN c SET NOT NULL")
	if err != nil {
		t.Fatalf("Parse SET NOT NULL: %v", err)
	}
	at, ok := stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetNotNull {
		t.Fatalf("SET NOT NULL: actions=%+v", at.Actions)
	}
	if at.Actions[0].ColumnName != "c" {
		t.Errorf("SET NOT NULL: ColumnName=%q want %q", at.Actions[0].ColumnName, "c")
	}

	stmts, err = Parse("ALTER TABLE t ALTER COLUMN c DROP NOT NULL")
	if err != nil {
		t.Fatalf("Parse DROP NOT NULL: %v", err)
	}
	at, ok = stmts[0].(*AlterTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableDropNotNull {
		t.Fatalf("DROP NOT NULL: actions=%+v", at.Actions)
	}
	if at.Actions[0].ColumnName != "c" {
		t.Errorf("DROP NOT NULL: ColumnName=%q want %q", at.Actions[0].ColumnName, "c")
	}
}

// TestParseAlterTableAddNotNull covers the PG18 named NOT NULL constraint form
// `ALTER TABLE ... ADD [CONSTRAINT name] NOT NULL col [NO INHERIT]` (DU-002
// slice 271). It records AlterTableAddNotNull with the column, optional explicit
// name, and the NO INHERIT flag so the executor records a contype='n' row whose
// conname round-trips through pg_dump as `CONSTRAINT <name> NOT NULL <col>`.
func TestParseAlterTableAddNotNull(t *testing.T) {
	for _, tc := range []struct {
		sql           string
		wantCol       string
		wantName      string
		wantNoInherit bool
	}{
		{"ALTER TABLE t ADD CONSTRAINT my_nn NOT NULL c", "c", "my_nn", false},
		{"ALTER TABLE t ADD NOT NULL c", "c", "", false},
		{"ALTER TABLE t ADD CONSTRAINT my_nn NOT NULL c NO INHERIT", "c", "my_nn", true},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAddNotNull {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		a := at.Actions[0]
		if a.ColumnName != tc.wantCol {
			t.Errorf("Parse(%q): ColumnName=%q want %q", tc.sql, a.ColumnName, tc.wantCol)
		}
		if a.ConstraintName != tc.wantName {
			t.Errorf("Parse(%q): ConstraintName=%q want %q", tc.sql, a.ConstraintName, tc.wantName)
		}
		if a.NoInherit != tc.wantNoInherit {
			t.Errorf("Parse(%q): NoInherit=%v want %v", tc.sql, a.NoInherit, tc.wantNoInherit)
		}
	}
}

// TestParseAlterTableAddNotNullNotValid covers the `ALTER TABLE ... ADD
// [CONSTRAINT name] NOT NULL col NOT VALID` trailer (alter_table.sql:915,
// `ADD CONSTRAINT dummy_constr NOT NULL id NOT VALID`). PG's
// ConstraintAttributeSpec is order-independent, so NOT VALID may precede or
// follow NO INHERIT. M0134-0002 C2 slice 10.
func TestParseAlterTableAddNotNullNotValid(t *testing.T) {
	for _, tc := range []struct {
		sql           string
		wantNotValid  bool
		wantNoInherit bool
	}{
		{"ALTER TABLE t ADD CONSTRAINT c NOT NULL col NOT VALID", true, false},
		{"ALTER TABLE t ADD CONSTRAINT c NOT NULL col NOT VALID NO INHERIT", true, true},
		{"ALTER TABLE t ADD CONSTRAINT c NOT NULL col NO INHERIT NOT VALID", true, true},
		{"ALTER TABLE t ADD CONSTRAINT c NOT NULL col", false, false},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAddNotNull {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		a := at.Actions[0]
		if a.NotValid != tc.wantNotValid {
			t.Errorf("Parse(%q): NotValid=%v want %v", tc.sql, a.NotValid, tc.wantNotValid)
		}
		if a.NoInherit != tc.wantNoInherit {
			t.Errorf("Parse(%q): NoInherit=%v want %v", tc.sql, a.NoInherit, tc.wantNoInherit)
		}
	}
}

// TestParseAlterTableAddCheckNoInherit covers the `ALTER TABLE ... ADD
// [CONSTRAINT name] CHECK (expr) [NO INHERIT]` trailer (connoinherit='t').
// PG's ConstraintAttributeSpec is order-independent, so NO INHERIT may precede
// or follow the NOT VALID/[NOT] ENFORCED block — alter_table.sql:420 has
// `check (a = 2) no inherit not valid` and :309/663/670/1582 trail a bare
// ` NO INHERIT`. M0134-0002 C2.
func TestParseAlterTableAddCheckNoInherit(t *testing.T) {
	for _, tc := range []struct {
		sql           string
		wantNoInherit bool
		wantNotValid  bool
	}{
		{"ALTER TABLE t ADD CONSTRAINT c CHECK (x > 0) NO INHERIT", true, false},
		{"ALTER TABLE t ADD CONSTRAINT c CHECK (x > 0)", false, false},
		{"ALTER TABLE t ADD CONSTRAINT c CHECK (a = 2) NO INHERIT NOT VALID", true, true},
		{"ALTER TABLE t ADD CONSTRAINT c CHECK (a = 2) NOT VALID NO INHERIT", true, true},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAddCheck {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		a := at.Actions[0]
		if a.NoInherit != tc.wantNoInherit {
			t.Errorf("Parse(%q): NoInherit=%v want %v", tc.sql, a.NoInherit, tc.wantNoInherit)
		}
		if a.NotValid != tc.wantNotValid {
			t.Errorf("Parse(%q): NotValid=%v want %v", tc.sql, a.NotValid, tc.wantNotValid)
		}
	}
}

// TestParseAlterTableRenameConstraint guards the `ALTER TABLE name RENAME
// CONSTRAINT old TO new` grammar (M0134-0002 C2): `ALTER TABLE t RENAME
// CONSTRAINT c1 TO c2` parses into a single AlterTableRenameConstraint action
// carrying OldConstraintName=c1 and NewName=c2. Mirrors the ALTER DOMAIN RENAME
// CONSTRAINT arm's shape (ddl.go RENAME branch).
func TestParseAlterTableRenameConstraint(t *testing.T) {
	for _, tc := range []struct {
		sql    string
		wantOK bool
	}{
		{"ALTER TABLE t RENAME CONSTRAINT c1 TO c2", true},
		{"ALTER TABLE t rename constraint c1 to c2", true},
		{"ALTER TABLE ONLY t RENAME CONSTRAINT c1 TO c2", true},
		// Not a valid RENAME form: missing TO (old constraint only).
		{"ALTER TABLE t RENAME CONSTRAINT c1", false},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			if tc.wantOK {
				t.Fatalf("Parse(%q): %v", tc.sql, err)
			}
			continue
		}
		if !tc.wantOK {
			t.Fatalf("Parse(%q): expected error, got %+v", tc.sql, stmts)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableRenameConstraint {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		a := at.Actions[0]
		if a.OldConstraintName != "c1" {
			t.Errorf("Parse(%q): OldConstraintName=%q want %q", tc.sql, a.OldConstraintName, "c1")
		}
		if a.NewName != "c2" {
			t.Errorf("Parse(%q): NewName=%q want %q", tc.sql, a.NewName, "c2")
		}
	}
}

// TestParseAlterTableRenameColumn covers the ALTER TABLE RENAME [COLUMN] form.
// COLUMN is optional in PG's grammar (opt_column: COLUMN | /*EMPTY*/,
// gram.y:9974; the RENAME opt_column name TO name production at gram.y:9720),
// so the bare form `RENAME a TO b` must parse identically to `RENAME COLUMN a
// TO b`. Also guards the sibling forms in the same arm: RENAME TO (table) and
// RENAME CONSTRAINT (slice 3). M0134-0002 C2 slice 8.
func TestParseAlterTableRenameColumn(t *testing.T) {
	for _, tc := range []struct {
		sql         string
		wantOK      bool
		wantKind    AlterTableActionKind
		wantOldName string
		wantNewName string
	}{
		// Bare form — COLUMN omitted, the slice-8 feature.
		{"ALTER TABLE t RENAME a TO b", true, AlterTableRenameColumn, "a", "b"},
		{"ALTER TABLE t RENAME COLUMN a TO b", true, AlterTableRenameColumn, "a", "b"},
		// Regression guards: table rename and constraint rename in the same arm.
		{"ALTER TABLE t RENAME TO t2", true, AlterTableRenameTable, "", "t2"},
		{"ALTER TABLE t RENAME CONSTRAINT c1 TO c2", true, AlterTableRenameConstraint, "c1", "c2"},
		// Not a valid RENAME form: missing TO (old column only).
		{"ALTER TABLE t RENAME a", false, 0, "", ""},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			if tc.wantOK {
				t.Fatalf("Parse(%q): %v", tc.sql, err)
			}
			continue
		}
		if !tc.wantOK {
			t.Fatalf("Parse(%q): expected error, got %+v", tc.sql, stmts)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != tc.wantKind {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		a := at.Actions[0]
		switch tc.wantKind {
		case AlterTableRenameColumn:
			if a.OldColumnName != tc.wantOldName {
				t.Errorf("Parse(%q): OldColumnName=%q want %q", tc.sql, a.OldColumnName, tc.wantOldName)
			}
		case AlterTableRenameConstraint:
			if a.OldConstraintName != tc.wantOldName {
				t.Errorf("Parse(%q): OldConstraintName=%q want %q", tc.sql, a.OldConstraintName, tc.wantOldName)
			}
		}
		if a.NewName != tc.wantNewName {
			t.Errorf("Parse(%q): NewName=%q want %q", tc.sql, a.NewName, tc.wantNewName)
		}
	}
}

// TestParseAlterTableInheritanceStarSuffix covers the ALTER TABLE relation-
// name trailing '*' (include descendants) form. PG lexes '*' as a plain
// symbol here (see relation_expr in postgres/src/backend/parser/gram.y);
// goopg's lexer produces TokenSymbol for '*' (lexer.go:391,424), matching the
// sibling star-suffix sites (ddl.go:5827, parser.go:1855,3484,
// select.go:1121,3039,4134,4285). M0134-0015b.
func TestParseAlterTableInheritanceStarSuffix(t *testing.T) {
	for _, tc := range []struct {
		sql      string
		wantKind AlterTableActionKind
	}{
		{"ALTER TABLE t* RENAME COLUMN a TO b", AlterTableRenameColumn},
		{"ALTER TABLE t* ADD COLUMN c int", AlterTableAddColumn},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != tc.wantKind {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		if at.Name.Name != "t" {
			t.Errorf("Parse(%q): Name=%+v want relation name %q (bare, star consumed)", tc.sql, at.Name, "t")
		}
	}
}

// TestParseCreateTableColumnCompression covers the inline `COMPRESSION <method>`
// clause in a CREATE TABLE column definition (`a text COMPRESSION lz4`), which
// threads the method onto ColumnDef.Compression. DU-002 slice 183.
func TestParseCreateTableColumnCompression(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t (a text COMPRESSION lz4, b text COMPRESSION pglz, d text)")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ct, ok := stmts[0].(*CreateTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(ct.Columns) != 3 {
		t.Fatalf("columns=%d want 3", len(ct.Columns))
	}
	if ct.Columns[0].Compression != "lz4" {
		t.Errorf("a.Compression=%q want lz4", ct.Columns[0].Compression)
	}
	if ct.Columns[1].Compression != "pglz" {
		t.Errorf("b.Compression=%q want pglz", ct.Columns[1].Compression)
	}
	if ct.Columns[2].Compression != "" {
		t.Errorf("d.Compression=%q want \"\"", ct.Columns[2].Compression)
	}
}

// TestParseCreateTableColumnNotNullNoInherit covers the inline column-level
// `NOT NULL NO INHERIT` form in CREATE TABLE (DU-002 slice 272). PG18 records the
// NOT NULL as a contype='n' pg_constraint row with connoinherit='t'; the parser
// must consume the optional ` NO INHERIT` trailer into ColumnDef.NotNullNoInherit
// so the executor can thread it onto the constraint. A plain `NOT NULL` (no
// trailer) must leave NotNullNoInherit false.
func TestParseCreateTableColumnNotNullNoInherit(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t (c integer NOT NULL NO INHERIT, d integer NOT NULL, e integer)")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ct, ok := stmts[0].(*CreateTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(ct.Columns) != 3 {
		t.Fatalf("columns=%d want 3", len(ct.Columns))
	}
	if !ct.Columns[0].NotNull || !ct.Columns[0].NotNullNoInherit {
		t.Errorf("c: NotNull=%v NotNullNoInherit=%v want both true", ct.Columns[0].NotNull, ct.Columns[0].NotNullNoInherit)
	}
	if !ct.Columns[1].NotNull || ct.Columns[1].NotNullNoInherit {
		t.Errorf("d: NotNull=%v NotNullNoInherit=%v want true/false", ct.Columns[1].NotNull, ct.Columns[1].NotNullNoInherit)
	}
	if ct.Columns[2].NotNull || ct.Columns[2].NotNullNoInherit {
		t.Errorf("e: NotNull=%v NotNullNoInherit=%v want false/false", ct.Columns[2].NotNull, ct.Columns[2].NotNullNoInherit)
	}
}

// TestParseCreateTableColumnNamedNotNull covers the inline column-level
// `CONSTRAINT <name> NOT NULL [NO INHERIT]` form in CREATE TABLE (DU-002 slice
// 273). PG18 lets a column carry an explicitly named NOT NULL; the parser must
// capture the user-given name into ColumnDef.NotNullConstraintName (and the
// optional ` NO INHERIT` trailer into NotNullNoInherit) so the executor threads
// the name onto the constraint and pg_dump re-emits the inline `CONSTRAINT
// <name> NOT NULL` form. Before this slice the inline CONSTRAINT switch had no
// NOT NULL arm, so the constraint was silently dropped by the default skip.
func TestParseCreateTableColumnNamedNotNull(t *testing.T) {
	stmts, err := Parse("CREATE TABLE t (c integer CONSTRAINT c_nn NOT NULL NO INHERIT, d integer CONSTRAINT d_nn NOT NULL, e integer NOT NULL)")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ct, ok := stmts[0].(*CreateTableStmt)
	if !ok {
		t.Fatalf("got %T", stmts[0])
	}
	if len(ct.Columns) != 3 {
		t.Fatalf("columns=%d want 3", len(ct.Columns))
	}
	// c: named NOT NULL with NO INHERIT.
	if !ct.Columns[0].NotNull || ct.Columns[0].NotNullConstraintName != "c_nn" || !ct.Columns[0].NotNullNoInherit {
		t.Errorf("c: NotNull=%v name=%q NoInherit=%v want true/\"c_nn\"/true",
			ct.Columns[0].NotNull, ct.Columns[0].NotNullConstraintName, ct.Columns[0].NotNullNoInherit)
	}
	// d: named NOT NULL, no NO INHERIT.
	if !ct.Columns[1].NotNull || ct.Columns[1].NotNullConstraintName != "d_nn" || ct.Columns[1].NotNullNoInherit {
		t.Errorf("d: NotNull=%v name=%q NoInherit=%v want true/\"d_nn\"/false",
			ct.Columns[1].NotNull, ct.Columns[1].NotNullConstraintName, ct.Columns[1].NotNullNoInherit)
	}
	// e: unnamed NOT NULL — NotNullConstraintName must stay empty.
	if !ct.Columns[2].NotNull || ct.Columns[2].NotNullConstraintName != "" {
		t.Errorf("e: NotNull=%v name=%q want true/\"\"",
			ct.Columns[2].NotNull, ct.Columns[2].NotNullConstraintName)
	}
}

// TestParseAlterTableSetStatistics covers `ALTER TABLE ... ALTER COLUMN c SET
// STATISTICS <n>` (DU-002 slice 184). The integer value (including a negative
// reset value like -1) is recorded in CheckExpr + ColumnName for the executor,
// which threads it onto pg_attribute.attstattarget for pg_dump round-trip.
func TestParseAlterTableSetStatistics(t *testing.T) {
	for _, tc := range []struct {
		sql     string
		wantCol string
		wantVal string
	}{
		{"ALTER TABLE t ALTER COLUMN c SET STATISTICS 100", "c", "100"},
		{"ALTER TABLE t ALTER COLUMN c SET STATISTICS 0", "c", "0"},
		{"ALTER TABLE t ALTER COLUMN c SET STATISTICS -1", "c", "-1"}, // reset to default
		{"ALTER TABLE t ALTER COLUMN c SET STATISTICS 10000", "c", "10000"},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetStatistics {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		if at.Actions[0].ColumnName != tc.wantCol {
			t.Errorf("Parse(%q): ColumnName=%q want %q", tc.sql, at.Actions[0].ColumnName, tc.wantCol)
		}
		if at.Actions[0].CheckExpr != tc.wantVal {
			t.Errorf("Parse(%q): CheckExpr=%q want %q", tc.sql, at.Actions[0].CheckExpr, tc.wantVal)
		}
	}
}


// TestParseAlterStatisticsSetStatistics pins parsing of
// `ALTER STATISTICS name SET STATISTICS n` into an AlterStatisticsStmt carrying
// the target (DU-002 slice 317). -1 resets to the default.
func TestParseAlterStatisticsSetStatistics(t *testing.T) {
	for _, tc := range []struct {
		sql        string
		wantName   string
		wantSchema string
		wantTarget int
		wantHas    bool
	}{
		{"ALTER STATISTICS s SET STATISTICS 100", "s", "", 100, true},
		{"ALTER STATISTICS s SET STATISTICS 0", "s", "", 0, true},
		{"ALTER STATISTICS s SET STATISTICS -1", "s", "", -1, true}, // reset
		{"ALTER STATISTICS public.s SET STATISTICS 250", "s", "public", 250, true},
		{"ALTER STATISTICS IF EXISTS s SET STATISTICS 5", "s", "", 5, true},
		{"ALTER STATISTICS s RENAME TO s2", "s", "", 0, false}, // no-op form
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		as, ok := stmts[0].(*AlterStatisticsStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if as.Name.Name != tc.wantName {
			t.Errorf("Parse(%q): Name=%q want %q", tc.sql, as.Name.Name, tc.wantName)
		}
		if as.Name.Schema != tc.wantSchema {
			t.Errorf("Parse(%q): Schema=%q want %q", tc.sql, as.Name.Schema, tc.wantSchema)
		}
		if as.HasTarget != tc.wantHas {
			t.Errorf("Parse(%q): HasTarget=%v want %v", tc.sql, as.HasTarget, tc.wantHas)
		}
		if tc.wantHas && as.Target != tc.wantTarget {
			t.Errorf("Parse(%q): Target=%d want %d", tc.sql, as.Target, tc.wantTarget)
		}
	}
}

// TestParseAlterStatisticsRenameOwnerSetSchema pins parsing of the
// RENAME TO / OWNER TO / SET SCHEMA forms of ALTER STATISTICS into an
// AlterStatisticsStmt's Action/NewName/NewOwner/NewSchema fields — previously
// these parsed to a fully unmodelled no-op (HasTarget=false, no Action),
// silently discarding the mutation. DU-002 slice 441.
func TestParseAlterStatisticsRenameOwnerSetSchema(t *testing.T) {
	for _, tc := range []struct {
		sql        string
		wantAction string
		wantValue  string
	}{
		{"ALTER STATISTICS s RENAME TO s2", "rename", "s2"},
		{"ALTER STATISTICS s OWNER TO alice", "owner", "alice"},
		{"ALTER STATISTICS s OWNER TO CURRENT_USER", "owner", "current_user"},
		{"ALTER STATISTICS s SET SCHEMA myschema", "setschema", "myschema"},
		{"ALTER STATISTICS IF EXISTS s SET SCHEMA myschema", "setschema", "myschema"},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		as, ok := stmts[0].(*AlterStatisticsStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if as.Action != tc.wantAction {
			t.Errorf("Parse(%q): Action=%q want %q", tc.sql, as.Action, tc.wantAction)
		}
		var got string
		switch tc.wantAction {
		case "rename":
			got = as.NewName
		case "owner":
			got = as.NewOwner
		case "setschema":
			got = as.NewSchema
		}
		if got != tc.wantValue {
			t.Errorf("Parse(%q): got %q want %q", tc.sql, got, tc.wantValue)
		}
		if as.HasTarget {
			t.Errorf("Parse(%q): HasTarget=true, want false for a RENAME/OWNER/SET SCHEMA form", tc.sql)
		}
	}
}

// TestParseAlterTableSetColumnOptions verifies the per-column attribute-option
// list (`ALTER COLUMN c SET (opt=value, …)`) is captured and normalized to PG's
// stored `name=value` form for pg_attribute.attoptions round-trip. DU-002 slice 185.
func TestParseAlterTableSetColumnOptions(t *testing.T) {
	for _, tc := range []struct {
		sql     string
		wantCol string
		wantOpt []string
	}{
		{"ALTER TABLE t ALTER COLUMN c SET (n_distinct = 0.5)", "c", []string{"n_distinct=0.5"}},
		{"ALTER TABLE t ALTER COLUMN c SET (n_distinct=0.5)", "c", []string{"n_distinct=0.5"}},
		{"ALTER TABLE t ALTER COLUMN c SET (n_distinct = -0.5)", "c", []string{"n_distinct=-0.5"}},
		{"ALTER TABLE t ALTER COLUMN c SET (n_distinct = 100)", "c", []string{"n_distinct=100"}},
		{"ALTER TABLE t ALTER COLUMN c SET (n_distinct = 0.5, n_distinct_inherited = -0.1)", "c",
			[]string{"n_distinct=0.5", "n_distinct_inherited=-0.1"}},
	} {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAlterColumnSet {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		if at.Actions[0].ColumnName != tc.wantCol {
			t.Errorf("Parse(%q): ColumnName=%q want %q", tc.sql, at.Actions[0].ColumnName, tc.wantCol)
		}
		got := at.Actions[0].SetOptions
		if len(got) != len(tc.wantOpt) {
			t.Fatalf("Parse(%q): SetOptions=%v want %v", tc.sql, got, tc.wantOpt)
		}
		for i := range got {
			if got[i] != tc.wantOpt[i] {
				t.Errorf("Parse(%q): SetOptions[%d]=%q want %q", tc.sql, i, got[i], tc.wantOpt[i])
			}
		}
	}
}

// TestParseAlterTableDetachPartition pins the partition-DETACH grammar,
// including the PG14+ `CONCURRENTLY` / `FINALIZE` trailer that follows the
// child name. A prior bug accepted the trailer BEFORE the child name, so the
// valid form `DETACH PARTITION child CONCURRENTLY` failed with a syntax error
// (the unconsumed CONCURRENTLY token) — the very first step of every
// detach-partition-concurrently isolation spec. M0118-0008.
func TestParseAlterTableDetachPartition(t *testing.T) {
	cases := []struct {
		sql         string
		wantChild   string
		wantConcurr bool
	}{
		{"ALTER TABLE d_listp DETACH PARTITION d_listp2", "d_listp2", false},
		{"ALTER TABLE d_listp DETACH PARTITION d_listp2 CONCURRENTLY", "d_listp2", true},
		{"ALTER TABLE d_listp DETACH PARTITION d_listp2 FINALIZE", "d_listp2", false},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableDetachPartition {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		act := at.Actions[0]
		if got := act.DetachPartitionChild.String(); got != tc.wantChild {
			t.Errorf("Parse(%q): child=%q want %q", tc.sql, got, tc.wantChild)
		}
		if act.DetachConcurrently != tc.wantConcurr {
			t.Errorf("Parse(%q): concurrently=%v want %v", tc.sql, act.DetachConcurrently, tc.wantConcurr)
		}
		if want := strings.HasSuffix(tc.sql, " FINALIZE"); act.DetachFinalize != want {
			t.Errorf("Parse(%q): finalize=%v want %v", tc.sql, act.DetachFinalize, want)
		}
	}
}

// TestParseAlterTableReplicaIdentity covers the REPLICA IDENTITY action in all
// four forms (DEFAULT / FULL / NOTHING / USING INDEX name). The mode is stored
// as the single-char relreplident code on ReplicaIdentityMode; the USING INDEX
// form additionally captures the index name on ReplicaIdentityIndex. The parsed
// action drives catalog.Table.ReplicaIdentity so pg_class.relreplident
// round-trips through pg_dump. DU-002 slice 305.
func TestParseAlterTableReplicaIdentity(t *testing.T) {
	cases := []struct {
		sql       string
		wantMode  string
		wantIndex string
	}{
		{"ALTER TABLE t REPLICA IDENTITY DEFAULT", "d", ""},
		{"ALTER TABLE t REPLICA IDENTITY FULL", "f", ""},
		{"ALTER TABLE t REPLICA IDENTITY NOTHING", "n", ""},
		{"ALTER TABLE t REPLICA IDENTITY USING INDEX t_pkey", "i", "t_pkey"},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableReplicaIdentity {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		act := at.Actions[0]
		if act.ReplicaIdentityMode != tc.wantMode {
			t.Errorf("Parse(%q): mode=%q want %q", tc.sql, act.ReplicaIdentityMode, tc.wantMode)
		}
		if act.ReplicaIdentityIndex != tc.wantIndex {
			t.Errorf("Parse(%q): index=%q want %q", tc.sql, act.ReplicaIdentityIndex, tc.wantIndex)
		}
	}
}

// TestParseAlterTableSetAccessMethod covers `ALTER TABLE ... SET ACCESS METHOD name`
// (PG15+). pg_dump emits this for partitioned tables whose relam differs from the
// default. goopg only supports `heap`; the executor rejects any other AM.
// DU-002: next blocker after NOT NULL colname in CREATE TABLE INHERITS.
func TestParseAlterTableSetAccessMethod(t *testing.T) {
	cases := []struct {
		sql      string
		wantAM   string
	}{
		{"ALTER TABLE t SET ACCESS METHOD heap", "heap"},
		{"ALTER TABLE t SET ACCESS METHOD HEAP", "heap"},
		{"ALTER TABLE public.part SET ACCESS METHOD heap", "heap"},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableSetAccessMethod {
			t.Fatalf("Parse(%q): actions=%+v", tc.sql, at.Actions)
		}
		act := at.Actions[0]
		if act.AccessMethodName != tc.wantAM {
			t.Errorf("Parse(%q): AccessMethodName=%q want %q", tc.sql, act.AccessMethodName, tc.wantAM)
		}
	}
}

// TestParseAlterTableTypeUsing covers `ALTER TABLE ... ALTER [COLUMN] c TYPE
// t [USING expr]` (M0134-0002 C2 slice 5). The TYPE arm previously consumed
// exactly `TYPE <typename>` and left an optional USING trailer unconsumed,
// which bubbled to the statement loop as `syntax error at or near ... (got
// using)`. Now the USING expression is parsed onto UsingExpr.
func TestParseAlterTableTypeUsing(t *testing.T) {
	cases := []struct {
		name     string
		sql      string
		wantType string
		wantExpr bool // whether a UsingExpr is expected
	}{
		{"no-using", "ALTER TABLE t ALTER COLUMN c TYPE integer", "integer", false},
		{"using-literal", "ALTER TABLE t ALTER c TYPE integer USING 0", "integer", true},
		{"using-cast", "ALTER TABLE t ALTER COLUMN c TYPE numeric USING b::numeric", "numeric", true},
		{"using-case-multiline", "ALTER TABLE t ALTER COLUMN c TYPE text\n" +
			"  using case when c is true then 'IT WAS TRUE'\n" +
			"  when c is false then 'IT WAS FALSE'\n" +
			"  else 'IT WAS NULL!' end", "text", true},
		{"using-bool-target", "alter table anothertab alter column atcol1 type boolean using atcol1::int", "boolean", true},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: Parse(%q): %v", tc.name, tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("%s: got %T", tc.name, stmts[0])
		}
		if len(at.Actions) != 1 || at.Actions[0].Kind != AlterTableAlterColumnType {
			t.Fatalf("%s: actions=%+v", tc.name, at.Actions)
		}
		act := at.Actions[0]
		if act.NewType.Name != tc.wantType {
			t.Errorf("%s: NewType.Name=%q want %q", tc.name, act.NewType.Name, tc.wantType)
		}
		if (act.UsingExpr != nil) != tc.wantExpr {
			t.Errorf("%s: UsingExpr present=%v want %v (expr=%+v)", tc.name, act.UsingExpr != nil, tc.wantExpr, act.UsingExpr)
		}
	}
}

// TestParseAlterTableAlterColumnMultiAction covers comma-separated
// `ALTER TABLE ... ALTER COLUMN ...` action lists (M0134-0002 C2 slice 6): each
// ALTER COLUMN sub-command becomes its own AlterTableAction instead of the old
// parseAlter early-return that left the comma unconsumed (syntax error
// "(got ,)"). This is the alter_table.sql regress shape.
func TestParseAlterTableAlterColumnMultiAction(t *testing.T) {
	cases := []struct {
		sql       string
		wantKinds []AlterTableActionKind
		wantCols  []string
	}{
		{
			"ALTER TABLE t ALTER COLUMN a SET NOT NULL, ALTER COLUMN b DROP NOT NULL",
			[]AlterTableActionKind{AlterTableSetNotNull, AlterTableDropNotNull},
			[]string{"a", "b"},
		},
		{
			"ALTER TABLE t ALTER COLUMN a TYPE bigint, ALTER COLUMN b SET DEFAULT 1",
			[]AlterTableActionKind{AlterTableAlterColumnType, AlterTableSetDefault},
			[]string{"a", "b"},
		},
	}
	for _, tc := range cases {
		stmts, err := Parse(tc.sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.sql, err)
		}
		at, ok := stmts[0].(*AlterTableStmt)
		if !ok {
			t.Fatalf("Parse(%q): got %T", tc.sql, stmts[0])
		}
		if len(at.Actions) != len(tc.wantKinds) {
			t.Fatalf("Parse(%q): actions=%+v want %d", tc.sql, at.Actions, len(tc.wantKinds))
		}
		for i, wantKind := range tc.wantKinds {
			act := at.Actions[i]
			if act.Kind != wantKind {
				t.Errorf("Parse(%q): actions[%d].Kind=%v want %v", tc.sql, i, act.Kind, wantKind)
			}
			if act.ColumnName != tc.wantCols[i] {
				t.Errorf("Parse(%q): actions[%d].ColumnName=%q want %q", tc.sql, i, act.ColumnName, tc.wantCols[i])
			}
		}
		// TYPE arm carries the target type; SET DEFAULT arm carries the expression.
		if tc.wantKinds[0] == AlterTableAlterColumnType {
			if got := at.Actions[0].NewType.Name; got != "bigint" {
				t.Errorf("Parse(%q): NewType.Name=%q want %q", tc.sql, got, "bigint")
			}
		}
		if tc.wantKinds[1] == AlterTableSetDefault {
			if at.Actions[1].DefaultExpr == nil {
				t.Errorf("Parse(%q): SET DEFAULT DefaultExpr is nil", tc.sql)
			}
		}
	}
}
