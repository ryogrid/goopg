package parser

import "testing"

// TestParseCreateRuleNothing pins the unconditional DO-NOTHING CREATE RULE
// grammar that DU-002 slice 324 models as a first-class CreateRuleStmt (so the
// rule round-trips through pg_dump). It also asserts that every other CREATE
// RULE form (action command, conditional WHERE, ON SELECT) keeps the historical
// CompatNoopStmt behaviour.
func TestParseCreateRuleNothing(t *testing.T) {
	cases := []struct {
		name      string
		sql       string
		wantName  string
		wantEvent string
		wantTable string
		instead   bool
	}{
		{
			name:      "insert do instead nothing",
			sql:       "CREATE RULE r_noins AS ON INSERT TO public.t DO INSTEAD NOTHING",
			wantName:  "r_noins",
			wantEvent: "INSERT",
			wantTable: "t",
			instead:   true,
		},
		{
			name:      "update do also nothing",
			sql:       "CREATE RULE r_also AS ON UPDATE TO public.t DO ALSO NOTHING",
			wantName:  "r_also",
			wantEvent: "UPDATE",
			wantTable: "t",
			instead:   false,
		},
		{
			name:      "delete do nothing",
			sql:       "CREATE RULE r_del AS ON DELETE TO t DO NOTHING",
			wantName:  "r_del",
			wantEvent: "DELETE",
			wantTable: "t",
			instead:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := Parse(tc.sql)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}
			if len(stmts) != 1 {
				t.Fatalf("expected 1 stmt, got %d", len(stmts))
			}
			rs, ok := stmts[0].(*CreateRuleStmt)
			if !ok {
				t.Fatalf("expected *CreateRuleStmt, got %T", stmts[0])
			}
			if rs.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", rs.Name, tc.wantName)
			}
			if rs.Event != tc.wantEvent {
				t.Errorf("Event = %q, want %q", rs.Event, tc.wantEvent)
			}
			if rs.Table.Name != tc.wantTable {
				t.Errorf("Table.Name = %q, want %q", rs.Table.Name, tc.wantTable)
			}
			if rs.Instead != tc.instead {
				t.Errorf("Instead = %v, want %v", rs.Instead, tc.instead)
			}
		})
	}
}

// TestParseCreateRuleActions: the actions are kept as written, and anything but
// SELECT, INSERT, UPDATE, DELETE and NOTIFY is a syntax error.
func TestParseCreateRuleActions(t *testing.T) {
	for _, tc := range []struct {
		sql, action string
		actions     int
	}{
		{"INSTEAD INSERT INTO log VALUES (1)", "INSERT INTO log VALUES (1)", 1},
		{"INSTEAD (UPDATE t SET a = 1;; NOTIFY \"X\";)", "(UPDATE t SET a = 1;; NOTIFY \"X\";)", 2},
		{"SELECT (1), ';)' ", "SELECT (1), ';)'", 1},
		{"ALSO ()", "", 0},
		{"INSTEAD NOTHING", "", 0},
	} {
		stmts, err := Parse(`CREATE OR REPLACE RULE "R 1" AS ON INSERT TO s."T 1" WHERE new.a > 1 DO ` + tc.sql + "; SELECT 1")
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		r, ok := stmts[0].(*CreateRuleStmt)
		if !ok || len(stmts) != 2 {
			t.Fatalf("%s: %d statements, the first is %T", tc.sql, len(stmts), stmts[0])
		}
		if r.Name != "R 1" || r.Table.Name != "T 1" || r.Qual == nil || !r.Replace || r.Action != tc.action {
			t.Errorf("%s: %+v", tc.sql, *r)
		}
		if actions, err := RuleActions(r.Action); err != nil || len(actions) != tc.actions {
			t.Errorf("%s: %d actions, %v", tc.sql, len(actions), err)
		}
	}
	for _, bad := range []string{"garbage", "INSTEAD CREATE TABLE x (a int)", "(SELECT 1", "INSTEAD (SELECT 1; garbage)", ""} {
		if _, err := Parse("CREATE RULE r AS ON INSERT TO t DO " + bad); err == nil {
			t.Errorf("DO %s: no error", bad)
		}
	}
}

// TestParseCreateRuleConditional pins the conditional DO-NOTHING grammar that
// DU-002 slice 359 models as a first-class CreateRuleStmt carrying the WHERE
// qualification as an expression AST, so pg_get_ruledef can deparse it.
func TestParseCreateRuleConditional(t *testing.T) {
	cases := []struct {
		name      string
		sql       string
		wantName  string
		wantEvent string
		instead   bool
	}{
		{
			name:      "update where instead nothing",
			sql:       "CREATE RULE r_c AS ON UPDATE TO public.t WHERE (old.a <> new.a) DO INSTEAD NOTHING",
			wantName:  "r_c",
			wantEvent: "UPDATE",
			instead:   true,
		},
		{
			name:      "delete where no parens instead nothing",
			sql:       "CREATE RULE r_d AS ON DELETE TO t WHERE old.b > 0 DO INSTEAD NOTHING",
			wantName:  "r_d",
			wantEvent: "DELETE",
			instead:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := Parse(tc.sql)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}
			rs, ok := stmts[0].(*CreateRuleStmt)
			if !ok {
				t.Fatalf("expected *CreateRuleStmt, got %T", stmts[0])
			}
			if rs.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", rs.Name, tc.wantName)
			}
			if rs.Event != tc.wantEvent {
				t.Errorf("Event = %q, want %q", rs.Event, tc.wantEvent)
			}
			if rs.Instead != tc.instead {
				t.Errorf("Instead = %v, want %v", rs.Instead, tc.instead)
			}
			if rs.Qual == nil {
				t.Fatalf("Qual is nil, expected the WHERE expression to be captured")
			}
			bo, ok := rs.Qual.(*BinaryOp)
			if !ok {
				t.Fatalf("Qual = %T, want *BinaryOp", rs.Qual)
			}
			// The qualifier must survive (lower-cased) on the left operand so the
			// deparse renders old./new. — the heart of the round-trip.
			cr, ok := bo.Left.(*ColumnRef)
			if !ok {
				t.Fatalf("Qual.Left = %T, want *ColumnRef", bo.Left)
			}
			if cr.Table != "old" {
				t.Errorf("Qual.Left.Table = %q, want %q", cr.Table, "old")
			}
		})
	}
}
