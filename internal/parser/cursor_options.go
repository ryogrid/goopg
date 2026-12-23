package parser

import "strings"

// CursorOptions are the words of a DECLARE CURSOR statement around its name.
type CursorOptions struct {
	Hold, Scroll bool
}

// ReadCursorOptions reads the options of the DECLARE CURSOR statement that
// starts at byte pos of sql (gram.y cursor_options, opt_hold). The grammar
// accepts them but does not keep them in DeclareCursorStmt, so they are read
// back from the text: everything between CURSOR and FOR is opt_hold.
func ReadCursorOptions(sql string, pos int) (o CursorOptions) {
	if pos < 0 || pos > len(sql) {
		return o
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
		return o
	}
	// The name, which may be quoted or spelled "cursor".
	if _, err := l.next(); err != nil {
		return o
	}
	for w, before := word(), ""; w != "cursor"; w, before = word(), w {
		switch w {
		case "":
			return CursorOptions{}
		case "scroll":
			o.Scroll = before != "no"
		}
	}
	o.Hold = word() == "with" && word() == "hold"
	return o
}
