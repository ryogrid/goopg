package parser

import "strings"

// CursorWithHold reports whether the DECLARE CURSOR statement that starts at
// byte pos of sql has WITH HOLD (gram.y opt_hold). The grammar accepts the
// clause but does not keep it in DeclareCursorStmt, so it is read back from the
// text: everything between CURSOR and FOR is opt_hold.
func CursorWithHold(sql string, pos int) bool {
	if pos < 0 || pos > len(sql) {
		return false
	}
	l := &lexer{src: sql, pos: pos}
	word := func() string {
		t, err := l.next()
		if err != nil || (t.Kind != TokenKeyword && t.Kind != TokenIdent) {
			return ""
		}
		return strings.ToLower(t.Value)
	}
	if word() != "declare" {
		return false
	}
	// The name, which may be quoted or spelled "cursor".
	if _, err := l.next(); err != nil {
		return false
	}
	for w := word(); w != "cursor"; w = word() {
		if w == "" {
			return false
		}
	}
	return word() == "with" && word() == "hold"
}
