package parser

import "testing"

// TestCreateTableConsTablespace: gram.y OptConsTableSpace on CREATE TABLE's
// column and table PRIMARY KEY / UNIQUE and on EXCLUDE (also in ALTER TABLE
// ADD) lands on the constraint's IndexTablespace. M0150-0101.
func TestCreateTableConsTablespace(t *testing.T) {
	for _, c := range []struct {
		sql  string
		want []string // IndexTablespace of each key, in order
	}{
		{"CREATE TABLE t (a int PRIMARY KEY USING INDEX TABLESPACE ts, b int UNIQUE USING INDEX TABLESPACE t2)", []string{"ts", "t2"}},
		{"CREATE TABLE t (a int UNIQUE NULLS NOT DISTINCT USING INDEX TABLESPACE ts)", []string{"ts"}},
		{"CREATE TABLE t (a int, b int, PRIMARY KEY (a) INCLUDE (b) USING INDEX TABLESPACE ts, UNIQUE (b) USING INDEX TABLESPACE pg_default)", []string{"ts", "pg_default"}},
		{"CREATE TABLE t (a int, CONSTRAINT k PRIMARY KEY (a) USING INDEX TABLESPACE ts DEFERRABLE)", []string{"ts"}},
		{"CREATE TABLE t (c int, EXCLUDE USING btree (c WITH =) USING INDEX TABLESPACE ts WHERE (c > 0))", []string{"ts"}},
		{"CREATE TABLE t (a int PRIMARY KEY)", []string{""}},
	} {
		stmts, err := Parse(c.sql)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		ct, ok := stmts[0].(*CreateTableStmt)
		if !ok {
			t.Errorf("%s: %T", c.sql, stmts[0])
			continue
		}
		var got []string
		for _, k := range ct.Constraints {
			if k.Key != nil {
				got = append(got, k.Key.IndexTablespace)
			}
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: keys %v, want %v", c.sql, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: keys %v, want %v", c.sql, got, c.want)
				break
			}
		}
	}
	stmts, err := Parse("ALTER TABLE t ADD EXCLUDE USING btree (c WITH =) USING INDEX TABLESPACE ts")
	if err != nil {
		t.Fatal(err)
	}
	at := stmts[0].(*AlterTableStmt)
	if len(at.Actions) != 1 || at.Actions[0].IndexTablespace != "ts" {
		t.Errorf("ALTER TABLE ADD EXCLUDE: %+v", at.Actions)
	}
}
