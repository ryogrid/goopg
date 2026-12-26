package plpgsql

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

const refcursor = "refcursor"

// CursorDecl is what the declaration of a bound cursor has besides its name.
type CursorDecl struct {
	Args    []*Declaration
	Query   string
	Options parser.CursorOptions
}

// OpenStmt is OPEN. Of Args, for a bound cursor, Query and Execute one is set at most.
type OpenStmt struct {
	pos     int
	Cursor  string
	Args    []parser.Expr // in the order of the declaration
	Query   string
	Execute *ExecuteStmt
	Options parser.CursorOptions
}

// FetchStmt is FETCH or MOVE.
type FetchStmt struct {
	pos       int
	Cursor    string
	Move      bool
	Direction parser.FetchDirection
	Count     int64
	Expr      parser.Expr // the count, if it is not nil
	Into      []string
}

// CloseStmt is CLOSE.
type CloseStmt struct {
	pos    int
	Cursor string
}

// ForCursorStmt is a loop over a bound cursor.
type ForCursorStmt struct {
	pos    int
	Label  string
	Var    *Declaration // a record of the loop
	Cursor string
	Args   []parser.Expr
	Body   []Stmt
}

func (s *OpenStmt) Pos() int      { return s.pos }
func (s *OpenStmt) plpgsqlStmtNode()     {}
func (s *FetchStmt) Pos() int     { return s.pos }
func (s *FetchStmt) plpgsqlStmtNode()    {}
func (s *CloseStmt) Pos() int     { return s.pos }
func (s *CloseStmt) plpgsqlStmtNode()    {}
func (s *ForCursorStmt) Pos() int { return s.pos }
func (s *ForCursorStmt) plpgsqlStmtNode() {}

// scroll is opt_scrollable; next is the token after it, counted from the current one.
func (p *bodyParser) scroll() (o parser.CursorOptions, next int) {
	switch {
	case isWord(p.cur(), "scroll"):
		return parser.CursorScroll, 1
	case isWord(p.cur(), "no") && isWord(p.peek(1), "scroll"):
		return parser.CursorNoScroll, 2
	}
	return 0, 0
}

// atCursor tells whether a declaration goes on as that of a cursor.
func (p *bodyParser) atCursor() bool {
	if p.isQuoted(p.cur()) {
		return false
	}
	o, next := p.scroll()
	return o != 0 || isWord(p.peek(next), "cursor")
}

// parseCursor reads the declaration of the bound cursor d after its name.
func (p *bodyParser) parseCursor(d *Declaration) error {
	c := &CursorDecl{}
	o, n := p.scroll()
	for ; n > 0; n-- {
		p.advance()
	}
	c.Options = o
	if !isWord(p.cur(), "cursor") {
		return p.unexpected()
	}
	d.typePos = p.advance().Pos
	leave := p.enter(scope{label: d.Name})
	defer leave()
	if p.acceptSymbol("(") {
		for {
			name := p.cur()
			if !p.isPLVarNameToken(name) {
				return p.unexpected()
			}
			if slices.ContainsFunc(c.Args, func(a *Declaration) bool { return a.Name == name.Value }) {
				return p.yyerror(name, "duplicate declaration")
			}
			p.advance()
			arg := &Declaration{pos: name.Pos, Name: name.Value}
			if err := p.declaredType(arg); err != nil {
				return err
			}
			c.Args = append(c.Args, arg)
			p.scopes[len(p.scopes)-1].vars = c.Args
			if p.acceptSymbol(")") {
				break
			}
			if !p.acceptSymbol(",") {
				return p.unexpected()
			}
		}
	}
	if !isWord(p.cur(), "is") && !isWord(p.cur(), "for") {
		return p.unexpected()
	}
	p.advance()
	var err error
	if c.Query, err = p.cursorQuery(); err != nil {
		return err
	}
	d.Type, d.Cursor = parser.ColumnType{Name: refcursor}, c
	return nil
}

// cursorQuery is read_sql_stmt.
func (p *bodyParser) cursorQuery() (string, error) {
	start, text, err := p.scanSQL(";", false, isSemicolon)
	if err == nil {
		p.advance()
		p.queries = append(p.queries, Query{Text: text, Pos: start})
	}
	return text, err
}

// cursorHere is the cursor variable that the current token names, whose name has used parts.
func (p *bodyParser) cursorHere() (d *Declaration, used int) {
	names := p.peekName()
	if names == nil {
		return nil, 0
	}
	if d, used = p.variable(names); d != nil && used == len(names) && d.Type.Name == refcursor && !d.Type.IsArray {
		return d, used
	}
	return nil, 0
}

// peekName is dottedName without its tokens being taken.
func (p *bodyParser) peekName() []string {
	at := p.idx
	defer func() { p.idx = at }()
	return p.dottedName()
}

// cursorVariable reads the variable of a cursor statement.
func (p *bodyParser) cursorVariable() (*Declaration, string, error) {
	at := p.cur()
	fail := func(code, format string, args ...any) (*Declaration, string, error) {
		return nil, "", &SyntaxError{Pos: at.Pos, Code: code, Message: fmt.Sprintf(format, args...)}
	}
	names := p.dottedName()
	if names == nil {
		return nil, "", p.unexpected()
	}
	d, used := p.variable(names)
	switch {
	case d == nil && p.outer != nil:
		return nil, "", p.notVariable(at.Pos, names)
	case d == nil:
		return nil, strings.Join(names, "."), nil
	case used < len(names) || p.cur().Value == "[" || d.IsRow || d.Type.Name == "record" && !d.Type.IsArray:
		return fail("42804", "cursor variable must be a simple variable")
	case (d.Type.Name != refcursor || d.Type.IsArray) && d.TypeOf == nil:
		return fail("42804", "variable \"%s\" must be of type cursor or refcursor", d.Name)
	case used == 2:
		return d, LabeledName(names[0], names[1]), nil
	}
	return d, names[0], nil
}

func (p *bodyParser) parseOpen() (Stmt, error) {
	s := &OpenStmt{pos: p.advance().Pos}
	d, name, err := p.cursorVariable()
	if err != nil {
		return nil, err
	}
	s.Cursor = name
	if d != nil && d.Cursor != nil {
		s.Args, err = p.cursorArgs(d, isSemicolon)
		return s, err
	}
	o, n := p.scroll()
	if s.Options = o; o == 0 && isWord(p.cur(), "no") {
		n = 1
	}
	for ; n > 0; n-- {
		p.advance()
	}
	if !p.acceptKeyword(parser.KwFor) {
		return nil, p.yyerror(p.cur(), "syntax error, expected \"FOR\"")
	}
	if t := p.cur(); t.Kind != parser.TokenKeyword || t.Keyword != parser.KwExecute {
		s.Query, err = p.cursorQuery()
		return s, err
	}
	s.Execute = &ExecuteStmt{pos: p.advance().Pos}
	using := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwUsing }
	s.Execute.Query, err = p.scanExprTo("USING or ;", func(t parser.Token) bool { return using(t) || isSemicolon(t) })
	if err == nil && using(p.cur()) {
		s.Execute.Using, err = p.usingArgs(", or ;", isSemicolon)
	}
	if err == nil {
		p.advance()
	}
	return s, err
}

// cursorArgs is read_cursor_args, with the token at which until holds.
func (p *bodyParser) cursorArgs(d *Declaration, until func(parser.Token) bool) ([]parser.Expr, error) {
	fail := func(pos int, format string, args ...any) error {
		return &SyntaxError{Pos: pos, Code: "42601", Message: fmt.Sprintf(format, args...)}
	}
	end := func() error {
		if !until(p.cur()) {
			return p.unexpected()
		}
		p.advance()
		return nil
	}
	params := d.Cursor.Args
	open := p.cur().Kind == parser.TokenSymbol && p.cur().Value == "("
	if len(params) == 0 {
		if open {
			return nil, fail(p.cur().Pos, "cursor \"%s\" has no arguments", d.Name)
		}
		return nil, end()
	}
	if !open {
		return nil, fail(p.cur().Pos, "cursor \"%s\" has arguments", d.Name)
	}
	p.advance()
	args, named := make([]parser.Expr, len(params)), false
	symbol := func(t parser.Token, v string) bool { return t.Kind == parser.TokenSymbol && t.Value == v }
	for i := range params {
		at := p.cur()
		to := i
		if next := p.peek(1); p.isPLVarNameToken(at) && next.Kind == parser.TokenOperator && (next.Value == ":=" || next.Value == "=>") {
			if to = slices.IndexFunc(params, func(a *Declaration) bool { return a.Name == at.Value }); to < 0 {
				return nil, fail(at.Pos, "cursor \"%s\" has no argument named \"%s\"", d.Name, at.Value)
			}
			p.advance()
			p.advance()
			named = true
		}
		if args[to] != nil {
			return nil, fail(at.Pos, "value for parameter \"%s\" of cursor \"%s\" specified more than once", params[to].Name, d.Name)
		}
		var err error
		args[to], err = p.scanExprTo(",\" or \")", func(t parser.Token) bool { return symbol(t, ",") || symbol(t, ")") })
		if err != nil {
			return nil, err
		}
		last := i == len(params)-1
		switch closed := symbol(p.cur(), ")"); {
		case closed && !last:
			return nil, fail(p.cur().Pos, "not enough arguments for cursor \"%s\"", d.Name)
		case !closed && last:
			return nil, fail(p.cur().Pos, "too many arguments for cursor \"%s\"", d.Name)
		}
		p.advance()
	}
	// PostgreSQL evaluates them as one list.
	var text strings.Builder
	starts := make([]int, len(args))
	for i, a := range args {
		if i > 0 {
			text.WriteString(", ")
		}
		starts[i] = text.Len()
		text.WriteString(p.sources[a].Text)
		if named {
			text.WriteString(" AS " + sqlkeywords.QuoteIdentifier(params[i].Name))
		}
	}
	for i, a := range args {
		src := p.sources[a]
		src.Offset += starts[i]
		src.Text = text.String()
		p.sources[a] = src
	}
	return args, end()
}

func (p *bodyParser) parseFetch() (Stmt, error) {
	at := p.advance()
	s := &FetchStmt{pos: at.Pos, Move: isWord(at, "move"), Count: 1}
	many, err := p.fetchDirection(s)
	if err != nil {
		return nil, err
	}
	if _, s.Cursor, err = p.cursorVariable(); err != nil {
		return nil, err
	}
	if s.Move {
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return s, nil
	}
	if !p.acceptKeyword(parser.KwInto) {
		return nil, p.unexpected()
	}
	if s.Into, _, err = p.intoTargets(); err != nil {
		return nil, err
	}
	if s.Into == nil || !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	if many {
		return nil, &SyntaxError{Pos: at.Pos, Code: "0A000", Message: "FETCH statement cannot return multiple rows"}
	}
	return s, nil
}

// fetchDirection is read_fetch_direction; many tells that the statement may have more than
// one row.
func (p *bodyParser) fetchDirection(s *FetchStmt) (many bool, err error) {
	t := p.cur()
	atFrom := func(t parser.Token) bool {
		return t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwFrom || t.Keyword == parser.KwIn)
	}
	number := func() error {
		s.Expr, err = p.scanExprTo("FROM or IN", atFrom)
		if err == nil {
			p.advance()
		}
		return err
	}
	word := func(w string) bool { return isWord(t, w) && !p.isQuoted(t) }
	switch {
	case t.Kind == parser.TokenEOF:
		return false, p.yyerror(t, "unexpected end of function definition")
	case word("next"):
	case word("prior"):
		s.Direction = parser.FetchBackward
	case word("first"):
		s.Direction = parser.FetchAbsolute
	case word("last"):
		s.Direction, s.Count = parser.FetchAbsolute, -1
	case word("absolute"), word("relative"):
		s.Direction = parser.FetchAbsolute
		if word("relative") {
			s.Direction = parser.FetchRelative
		}
		p.advance()
		return false, number()
	case word("all"):
		s.Count, many = parser.FetchAll, true
	case word("forward"), word("backward"): // complete_direction
		if word("backward") {
			s.Direction = parser.FetchBackward
		}
		p.advance()
		switch t := p.cur(); {
		case t.Kind == parser.TokenEOF:
			return false, p.yyerror(t, "unexpected end of function definition")
		case atFrom(t):
			p.advance()
			return false, nil
		case !isWord(t, "all"):
			return true, number()
		}
		s.Count, many = parser.FetchAll, true
	case atFrom(t):
		p.advance()
		return false, nil
	default:
		if names := p.peekName(); names != nil {
			if d, _ := p.variable(names); d != nil || p.outer == nil {
				return false, nil
			}
		}
		return true, number()
	}
	p.advance()
	if !atFrom(p.cur()) {
		return false, p.yyerror(p.cur(), "expected FROM or IN")
	}
	p.advance()
	return many, nil
}

func (p *bodyParser) parseClose() (Stmt, error) {
	s := &CloseStmt{pos: p.advance().Pos}
	var err error
	if _, s.Cursor, err = p.cursorVariable(); err == nil && !p.acceptSymbol(";") {
		err = p.unexpected()
	}
	return s, err
}

// parseForCursor reads a loop over the cursor d from its name on.
func (p *bodyParser) parseForCursor(pos int, label string, vars [][]string, varPos int, d *Declaration, used int) (Stmt, error) {
	at := p.cur().Pos
	names := p.dottedName()
	switch {
	case len(vars) > 1:
		return nil, &SyntaxError{Pos: varPos, Code: "42601", Message: "cursor FOR loop must have only one target variable"}
	case d.Cursor == nil:
		return nil, &SyntaxError{Pos: at, Code: "42601", Message: "cursor FOR loop must use a bound cursor variable"}
	}
	s := &ForCursorStmt{pos: pos, Label: label, Cursor: names[0], Var: &Declaration{pos: varPos, Name: vars[0][0], Type: parser.ColumnType{Name: "record"}}}
	if used == 2 {
		s.Cursor = LabeledName(names[0], names[1])
	}
	var err error
	s.Args, err = p.cursorArgs(d, func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop })
	if err != nil {
		return nil, err
	}
	s.Body, err = p.parseLoopBody(label, s.Var)
	return s, err
}
