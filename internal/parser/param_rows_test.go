package parser

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestParamRowsParseAsTheGrammarDoes compares the bulk INSERT that cutParamRows
// shortens with the tree, or the error, of the grammar alone.
func TestParamRowsParseAsTheGrammarDoes(t *testing.T) {
	rows := func(n int, row func(i int) string) string {
		var b []string
		for i := range n {
			b = append(b, row(i))
		}
		return strings.Join(b, ", ")
	}
	two := rows(40, func(i int) string { return fmt.Sprintf("($%d, $%d)", 2*i+1, 2*i+2) })
	for _, c := range []struct {
		sql string
		cut bool
	}{
		{"INSERT INTO s.t(a, b) VALUES " + two, true},
		{"insert into t as x values " + two + ";", true},
		{"INSERT INTO t(a[1], b.c) OVERRIDING USER VALUE VALUES " + two + " ON CONFLICT DO NOTHING RETURNING a, $81", true},
		{"INSERT INTO t VALUES " + rows(40, func(i int) string { return fmt.Sprintf("($%d, DEFAULT)", i+1) }) + " RETURNING *", true},
		{"INSERT INTO t VALUES " + two + ", ($81)", true},
		{"INSERT INTO t VALUES " + two + " ORDER BY 1", false},
		{"INSERT INTO t VALUES " + two + " UNION SELECT 1, 2", false},
		{"INSERT INTO t VALUES " + two + ",", false},
		{"INSERT INTO t VALUES " + two + ", ()", false},
		{"INSERT INTO t VALUES " + two + ", ($1.f, $2)", false},
		{"INSERT INTO t VALUES " + two + ", ($1 + 1, $2)", false},
		{"INSERT INTO t VALUES " + two + ", (default, 'a')", false},
		{"INSERT INTO t VALUES " + two + " ON CONFLICT RETURN", true},
		{"INSERT INTO t(a, b VALUES " + two, false},
		{"INSERT INTO t SELECT * FROM (VALUES " + two + ") v", false},
		{"SELECT * FROM (VALUES " + two + ") v", false},
	} {
		toks, err := lexInto(nil, c.sql)
		if err != nil {
			t.Fatal(err)
		}
		if _, cut := cutParamRows(toks); (cut != nil) != c.cut {
			t.Errorf("%.60s … %s: rows cut = %v, want %v", c.sql, c.sql[len(c.sql)-15:], cut != nil, c.cut)
		}
		want, wantErr := parseTokens(c.sql, toks)
		got, gotErr := ParseOneSrc(c.sql, toks)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotErr, wantErr) {
			t.Errorf("%.60s … %s: got %v %v, want %v %v", c.sql, c.sql[len(c.sql)-15:], got, gotErr, want, wantErr)
		}
	}
}
