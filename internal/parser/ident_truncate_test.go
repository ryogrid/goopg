package parser

import (
	"strings"
	"testing"
)

// TestIdentifierTruncation pins M0150-0154: the scanner clips an identifier
// of NAMEDATALEN bytes or more to NAMEDATALEN-1 at a character boundary
// (truncate_identifier) and reports it once per occurrence; a string literal
// is left alone, and a short query is not lexed again.
func TestIdentifierTruncation(t *testing.T) {
	long := strings.Repeat("B", 70)
	want := strings.Repeat("b", 63)
	stmts, err := Parse("select " + long + ".a from " + long)
	if err != nil || len(stmts) != 1 {
		t.Fatalf("parse: %v", err)
	}
	notes := IdentifierTruncationNotices("select " + long + ".a from " + long + ", '" + long + "'")
	if len(notes) != 2 || notes[0] != `identifier "`+strings.ToLower(long)+`" will be truncated to "`+want+`"` {
		t.Errorf("notices: %q", notes)
	}
	multi := strings.Repeat("é", 40) // 80 bytes: 31 characters are 62 bytes
	if got := IdentifierTruncationNotices(`select "` + multi + `"`); len(got) != 1 || !strings.HasSuffix(got[0], `"`+strings.Repeat("é", 31)+`"`) {
		t.Errorf("multibyte: %q", got)
	}
	if IdentifierTruncationNotices(`select "a", "b" from t where x = 1 and "a long but fine name" > 0`) != nil {
		t.Error("a query with short quoted identifiers has no notice")
	}
	if mayHaveLongIdent(`select "a", "b" from t where x = 1 and "a long but fine name" > 0`) {
		t.Error("short quoted identifiers skip the second scan")
	}
}
