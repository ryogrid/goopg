package parser

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A parser that goes back to the pool holds nothing of the statement, of whatever depth,
// also after a syntax error.
func TestPooledParserIsClean(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1",
		"SELECT a FROM t WHERE (a = 1 AND b IN (1, 2)) OR (a = 2 AND (b = 3 OR (c LIKE 'x' AND d < 5)))",
		"SELECT " + strings.Repeat("(", 40) + "1" + strings.Repeat(")", 40),
		"SELECT " + strings.Repeat("(", 200) + "1" + strings.Repeat(")", 200),
		"SELECT ((((a + ) FROM t",
	} {
		p := new(yyParserImpl)
		saved := parserPool.New
		parserPool.New = func() any { return p }
		for parserPool.Get().(*yyParserImpl) != p { // empties the pool
		}
		_, _ = Parse(sql)
		parserPool.New = saved
		if !reflect.ValueOf(p.stack).IsZero() || !reflect.ValueOf(p.lval).IsZero() {
			t.Errorf("%.60s: the parser still holds parts of the statement", sql)
		}
	}
}

// Each step of the parser copies a whole yySymType; see box.
func TestSymTypeMembersAreSmall(t *testing.T) {
	for i, ty := 0, reflect.TypeOf(yySymType{}); i < ty.NumField(); i++ {
		if f := ty.Field(i); f.Type.Size() > 32 || f.Type.Size() > 16 && !slices.Contains([]string{"exprs", "strs", "targets", "qn"}, f.Name) {
			t.Errorf("%s has %d bytes", f.Name, f.Type.Size())
		}
	}
}

func TestTok3Index(t *testing.T) {
	for i := 0; i+1 < len(yyTok3) && yyTok3[i] != 0; i += 2 {
		if got := tok3Index(int(yyTok3[i])); got != i {
			t.Fatalf("token %d: %d, want %d", yyTok3[i], got, i)
		}
	}
	if got := tok3Index(1 << 20); got != 0 {
		t.Errorf("an unknown token: %d", got)
	}
}
