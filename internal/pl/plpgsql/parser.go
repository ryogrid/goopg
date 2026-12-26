package plpgsql

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// SyntaxError is the typed error returned from Parse on malformed
// input. Pos is the 0-based byte offset within the body source.
//
// Code is the SQLSTATE of an error whose message is PostgreSQL's, else empty.
type SyntaxError struct {
	Pos     int
	Message string
	Code    string
	Hint    string
	// NoPos is set if PostgreSQL gives no position.
	NoPos bool
	// Context is a line of the context.
	Context string
	// Near is the position whose line PostgreSQL names as "near line".
	Near int
}

func (e *SyntaxError) Error() string {
	if e.Code != "" {
		return e.Message
	}
	return fmt.Sprintf("plpgsql: syntax error at byte %d: %s", e.Pos, e.Message)
}

// Parse parses a PL/pgSQL routine body — the bytes that lived
// between the dollar-quote delimiters — into an AST. Stage A 4a
// scope: BEGIN/END + RETURN. Stage A 4b extends the body to
// optional DECLARE prefix + assignment:
//
//	body         ::= [decl_section] 'BEGIN' stmt_list 'END' [';']
//	decl_section ::= 'DECLARE' decl+
//	decl         ::= ident type [ ('DEFAULT'|':=') sql_expr ] ';'
//	stmt         ::= 'RETURN' sql_expr ';'
//	              |  ident ':=' sql_expr ';'
//
// IF / ELSIF / ELSE, LOOP / WHILE / FOR, EXIT / CONTINUE, PERFORM,
// SELECT INTO, and embedded SQL arrive in subsequent slices.
func Parse(src string) (*Block, error) { return ParseFunction(src, nil) }

// ParseFunction is Parse with the check that the variables that are assigned to exist,
// which needs those from outside.
func ParseFunction(src string, outer *Outer) (*Block, error) {
	src, conflict, err := cutOptions(src)
	if err != nil {
		return nil, err
	}
	toks, err := parser.Lex(src)
	if err != nil {
		// LexError already pins the byte offset cleanly; wrap it
		// so callers see a plpgsql.SyntaxError typed envelope
		// without losing the location.
		if le, ok := err.(*parser.LexError); ok {
			if le.Message == "unterminated string literal" {
				return nil, &SyntaxError{Pos: le.Pos, Code: "42601", Message: fmt.Sprintf("unterminated quoted string at or near \"%s\"", src[le.Pos:])}
			}
			return nil, &SyntaxError{Pos: le.Pos, Message: le.Message}
		}
		return nil, &SyntaxError{Pos: 0, Message: err.Error()}
	}
	for i := range toks { // isPLVarNameToken knows them by their source
		if toks[i].Kind == parser.TokenQuotedIdent {
			toks[i].Kind = parser.TokenIdent
		}
	}
	p := &bodyParser{src: src, tokens: toks, outer: outer}
	if outer != nil {
		s := scope{label: outer.Function}
		for _, name := range outer.Vars {
			d := &Declaration{Name: name, outer: true}
			if slices.Contains(outer.Refcursors, name) {
				d.Type.Name = refcursor
			}
			s.vars = append(s.vars, d)
		}
		p.scopes = []scope{s}
	}
	b, err := p.parseTopBlock()
	if err != nil {
		if se, ok := err.(*SyntaxError); ok {
			se.Near = p.latest
		}
		return nil, err
	}
	b.Numbered = slices.ContainsFunc(toks, func(t parser.Token) bool { return t.Kind == parser.TokenParam })
	b.VariableConflict, b.Declared, b.Sources, b.Returns = conflict, p.declared, p.sources, p.returns
	b.Queries = p.queries
	return b, nil
}

// cutOptions blanks the options before the outermost block (comp_options), which are no
// SQL tokens, and returns the last #variable_conflict.
func cutOptions(src string) (rest, conflict string, err error) {
	word := func(i int) int {
		for i < len(src) && (src[i] == '_' || src[i] >= 'a' && src[i] <= 'z' || src[i] >= 'A' && src[i] <= 'Z') {
			i++
		}
		return i
	}
	for i := 0; ; {
		i = skipSpaceAndComments(src, i)
		if i >= len(src) || src[i] != '#' {
			return src, conflict, nil
		}
		nameEnd := word(i + 1)
		start := skipSpaceAndComments(src, nameEnd)
		end := word(start)
		name, value := strings.ToLower(src[i+1:nameEnd]), strings.ToLower(src[start:end])
		switch {
		case name == "option" && value == "dump":
		case name == "print_strict_params" && (value == "on" || value == "off"):
		case name == "variable_conflict" && (value == "error" || value == "use_variable" || value == "use_column"):
			conflict = value
		default:
			return "", "", &SyntaxError{Pos: i, Message: fmt.Sprintf("syntax error at or near %q", "#")}
		}
		src = src[:i] + strings.Repeat(" ", end-i) + src[end:]
		i = end
	}
}

// skipSpaceAndComments is the position of the next token at or after i.
func skipSpaceAndComments(src string, i int) int {
	for i < len(src) {
		switch {
		case strings.IndexByte(" \t\r\n\f\v", src[i]) >= 0:
			i++
		case strings.HasPrefix(src[i:], "--"):
			n := strings.IndexByte(src[i:], '\n')
			if n < 0 {
				return len(src)
			}
			i += n
		case strings.HasPrefix(src[i:], "/*"):
			n := strings.Index(src[i+2:], "*/")
			if n < 0 {
				return i
			}
			i += n + 4
		default:
			return i
		}
	}
	return i
}

type bodyParser struct {
	src    string
	tokens []parser.Token
	idx    int
	// scopes are the blocks and loops around the current token.
	scopes   []scope
	outer    *Outer // nil if not known
	declared []*Declaration
	sources  map[parser.Expr]Source
	returns  []Return
	queries  []Query
	// latest is the position of the last declaration or completed statement
	// (plpgsql_latest_lineno).
	latest int
	cases  int // the CASE statements with a test expression so far
}

// intoTargets reads `[STRICT] target, ...` after INTO.
func (p *bodyParser) intoTargets() (targets []string, strict bool, err error) {
	if st := p.cur(); st.Kind == parser.TokenIdent && strings.EqualFold(st.Value, "strict") {
		strict = true
		p.advance()
	}
	targets, err = p.targetList()
	return targets, strict, err
}

// targetList reads variables and fields of records, separated by commas.
func (p *bodyParser) targetList() (targets []string, err error) {
	names, positions := p.nameList()
	for i, n := range names {
		t, err := p.targetName(positions[i], n)
		if err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// nameList reads names of up to three parts, separated by commas.
func (p *bodyParser) nameList() (names [][]string, positions []int) {
	for {
		at := p.cur().Pos
		name := p.dottedName()
		if name == nil {
			return names, positions
		}
		names, positions = append(names, name), append(positions, at)
		if !p.acceptSymbol(",") {
			return names, positions
		}
	}
}

// dottedName reads a name with its parts, nil if there is none.
func (p *bodyParser) dottedName() (name []string) {
	if t := p.cur(); t.Kind == parser.TokenParam {
		p.advance()
		return []string{"$" + strings.TrimPrefix(t.Value, "$")}
	}
	if !p.isPLVarNameToken(p.cur()) {
		return nil
	}
	name = []string{p.advance().Value}
	for p.cur().Kind == parser.TokenSymbol && p.cur().Value == "." && isLabel(p.peek(1)) {
		p.advance()
		name = append(name, p.advance().Value)
	}
	return name
}

func (p *bodyParser) cur() parser.Token {
	if p.idx >= len(p.tokens) {
		return parser.Token{Kind: parser.TokenEOF}
	}
	return p.tokens[p.idx]
}

// identStartsAssignment reports whether the token after the current
// statement-leading identifier is one of the continuations pl_gram.y's
// stmt_execsql T_WORD arm treats as an assignment attempt: `=`, `:=`, `[`
// or `.` (postgres/src/pl/plpgsql/src/pl_gram.y, stmt_execsql).
func (p *bodyParser) identStartsAssignment() bool {
	if p.idx+1 >= len(p.tokens) {
		return true // let parseAssign report the truncated statement
	}
	return assigns(p.tokens[p.idx+1]) || p.tokens[p.idx+1].Kind == parser.TokenSymbol && p.tokens[p.idx+1].Value == "."
}

// assigns tells whether t, after a name, begins the rest of an assignment. A literal
// '[' has the same value.
func assigns(t parser.Token) bool {
	if t.Kind != parser.TokenSymbol && t.Kind != parser.TokenOperator {
		return false
	}
	return t.Value == "=" || t.Value == ":=" || t.Value == "["
}

// peek returns the token n positions after the current one (EOF past the end).
func (p *bodyParser) peek(n int) parser.Token {
	if p.idx+n >= len(p.tokens) {
		return parser.Token{Kind: parser.TokenEOF}
	}
	return p.tokens[p.idx+n]
}

func (p *bodyParser) advance() parser.Token {
	t := p.cur()
	p.idx++
	return t
}

func (p *bodyParser) errAt(pos int, format string, args ...interface{}) error {
	return &SyntaxError{Pos: pos, Message: fmt.Sprintf(format, args...)}
}

// isLabel tells whether t can name a field, as every keyword can.
func isLabel(t parser.Token) bool {
	return t.Kind == parser.TokenIdent || t.Kind == parser.TokenKeyword
}

// unexpected is the error of the grammar for the current token.
func (p *bodyParser) unexpected() error { return p.yyerror(p.cur(), "syntax error") }

// yyerror is plpgsql_yyerror for the token t.
func (p *bodyParser) yyerror(t parser.Token, msg string) error {
	if t.Kind == parser.TokenEOF {
		return &SyntaxError{Pos: len(p.src), Code: "42601", Message: msg + " at end of input"}
	}
	return &SyntaxError{Pos: t.Pos, Code: "42601", Message: fmt.Sprintf("%s at or near \"%s\"", msg, p.source(t))}
}

// source is the token t as it is written; a name with its parts is one token.
func (p *bodyParser) source(t parser.Token) string {
	end := p.end(t)
	if p.isPLVarNameToken(t) {
		at := slices.IndexFunc(p.tokens, func(o parser.Token) bool { return o.Pos == t.Pos })
		for i := at; i+2 < len(p.tokens) && i < at+4 && p.tokens[i+1].Value == "." && isLabel(p.tokens[i+2]); i += 2 {
			end = p.end(p.tokens[i+2])
		}
	}
	return p.src[t.Pos:end]
}

// end is the position after the token t.
func (p *bodyParser) end(t parser.Token) int {
	src := p.src[t.Pos:]
	if t.Kind == parser.TokenStringLit || p.isQuoted(t) {
		if src[0] == '$' {
			tag := src[:strings.IndexByte(src[1:], '$')+2]
			return t.Pos + 2*len(tag) + strings.Index(src[len(tag):], tag)
		}
		i := strings.IndexAny(src, `'"`)
		quote, escapes := src[max(i, 0)], i == 1 && src[0]|0x20 == 'e'
		for i++; i < len(src); i++ {
			if src[i] == '\\' && escapes {
				i++
			} else if src[i] == quote {
				if i+1 == len(src) || src[i+1] != quote {
					return t.Pos + i + 1
				}
				i++
			}
		}
		return len(p.src)
	}
	if t.Value != "" && len(src) >= len(t.Value) && strings.EqualFold(src[:len(t.Value)], t.Value) {
		return t.Pos + len(t.Value)
	}
	for _, next := range p.tokens { // a number in another notation
		if next.Pos > t.Pos {
			return t.Pos + len(strings.TrimRight(p.src[t.Pos:min(next.Pos, len(p.src))], " \t\r\n"))
		}
	}
	return len(p.src)
}

// exprError is the error of the SQL parser for the expression that starts at pos.
func (p *bodyParser) exprError(pos, textLen int, err error) error {
	se, ok := err.(*parser.SyntaxError)
	if !ok {
		return p.errAt(pos, "%v", err)
	}
	code := se.Code
	if code == "" {
		code = "42601"
	}
	msg := se.Message
	if !se.Raw {
		msg = fmt.Sprintf("syntax error at or near \"%s\"", msg)
	}
	if strings.HasSuffix(msg, "at end of input") {
		pos += textLen
	} else {
		pos += se.Pos
	}
	return &SyntaxError{Pos: pos, Code: code, Message: msg}
}

func (p *bodyParser) acceptKeyword(kw parser.Keyword) bool {
	t := p.cur()
	if t.Kind == parser.TokenKeyword && t.Keyword == kw {
		p.advance()
		return true
	}
	return false
}

func (p *bodyParser) expectKeyword(kw parser.Keyword) (parser.Token, error) {
	t := p.cur()
	if t.Kind == parser.TokenKeyword && t.Keyword == kw {
		p.advance()
		return t, nil
	}
	return parser.Token{}, p.unexpected()
}

func (p *bodyParser) acceptSymbol(sym string) bool {
	t := p.cur()
	if t.Kind == parser.TokenSymbol && t.Value == sym {
		p.advance()
		return true
	}
	return false
}

// parseTopBlock parses the outermost block, whose semicolon is optional.
func (p *bodyParser) parseTopBlock() (*Block, error) {
	label, err := p.parseLabel()
	if err != nil {
		return nil, err
	}
	block, err := p.parseBlock(label)
	if err != nil {
		return nil, err
	}
	p.acceptSymbol(";")
	if p.cur().Kind != parser.TokenEOF {
		return nil, p.unexpected()
	}
	return block, nil
}

// parseBlock parses `[DECLARE decls] BEGIN stmts [EXCEPTION ...] END [label]`.
func (p *bodyParser) parseBlock(label string) (*Block, error) {
	block := &Block{Label: label}
	var err error
	if p.acceptKeyword(parser.KwDeclare) {
		if block.Declarations, err = p.parseDeclSection(label); err != nil {
			return nil, err
		}
	}
	begin, err := p.expectKeyword(parser.KwBegin)
	if err != nil {
		return nil, err
	}
	block.pos = begin.Pos
	defer p.enter(scope{label: label, vars: block.Declarations})()
	stmts, handlers, err := p.parseStmtListWithException(parser.KwEnd)
	if err != nil {
		return nil, err
	}
	block.Statements = stmts
	if handlers != nil {
		// The statements before EXCEPTION are those whose errors the handlers catch.
		// M0118-0009 (intra-grant-inplace perm 10, design 0118-0117).
		handlers.TryBody = stmts
		block.Statements = []Stmt{handlers}
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	end := p.cur()
	if p.isPLVarNameToken(end) {
		p.advance()
	}
	return block, p.checkEndLabel(label, end)
}

// parseStmtListWithException parses statements until END or EXCEPTION.
// If EXCEPTION is found, parses the handler blocks and returns them
// as an *ExceptionBlock alongside the main statements. M0097-0012.
func (p *bodyParser) parseStmtListWithException(terminators ...parser.Keyword) ([]Stmt, *ExceptionBlock, error) {
	var stmts []Stmt
Loop:
	for {
		t := p.cur()
		if t.Kind == parser.TokenEOF {
			return nil, nil, p.unexpected()
		}
		if t.Kind == parser.TokenKeyword {
			for _, term := range terminators {
				if t.Keyword == term {
					break Loop
				}
			}
		}
		// Check for EXCEPTION (identifier).
		if t.Kind == parser.TokenIdent && strings.EqualFold(t.Value, "exception") {
			excBlock, err := p.parseExceptionBlock()
			if err != nil {
				return stmts, nil, err
			}
			return stmts, excBlock, nil
		}
		stmt, err := p.parseStmt()
		if err != nil {
			return nil, nil, err
		}
		stmts, p.latest = append(stmts, stmt), t.Pos
	}
	return stmts, nil, nil
}

// parseExceptionBlock parses EXCEPTION WHEN ... THEN ... (END handled by caller).
// M0097-0012.
func (p *bodyParser) parseExceptionBlock() (*ExceptionBlock, error) {
	pos := p.cur().Pos
	p.advance() // consume "exception"
	excBlk := &ExceptionBlock{pos: pos}
	for {
		t := p.cur()
		// Stop at END (the caller will consume it).
		if t.Kind == parser.TokenKeyword && t.Keyword == parser.KwEnd {
			break
		}
		if t.Kind == parser.TokenEOF {
			break
		}
		// Parse WHEN conditions THEN stmts.
		if !(t.Kind == parser.TokenIdent && strings.EqualFold(t.Value, "when")) &&
			!(t.Kind == parser.TokenKeyword && t.Keyword == parser.KwWhen) {
			break
		}
		p.advance() // consume WHEN
		conditions, err := p.parseConditions()
		if err != nil {
			return nil, err
		}
		// Parse handler body until next WHEN or END.
		leave := p.enter(scope{vars: []*Declaration{{Name: "sqlstate", Constant: true}, {Name: "sqlerrm", Constant: true}}})
		handlerStmts, _, err := p.parseStmtListWithException(parser.KwEnd, parser.KwWhen)
		leave()
		if err != nil {
			return nil, err
		}
		// Check if stopped at WHEN (not END).
		if ht := p.cur(); ht.Kind == parser.TokenKeyword && ht.Keyword == parser.KwEnd {
			excBlk.Handlers = append(excBlk.Handlers, &ExceptionHandler{
				Conditions: conditions, Body: handlerStmts,
			})
			break
		}
		excBlk.Handlers = append(excBlk.Handlers, &ExceptionHandler{
			Conditions: conditions, Body: handlerStmts,
		})
	}
	return excBlk, nil
}

// parseConditions parses `condition [OR ...] THEN`.
func (p *bodyParser) parseConditions() (conditions []string, err error) {
	for {
		t := p.cur()
		if !p.isPLVarNameToken(t) {
			return nil, p.unexpected()
		}
		p.advance()
		if strings.EqualFold(t.Value, "sqlstate") {
			code := p.cur()
			if code.Kind != parser.TokenStringLit {
				return nil, p.unexpected()
			}
			if len(code.Value) != 5 || strings.Trim(code.Value, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
				return nil, p.yyerror(code, "invalid SQLSTATE code")
			}
			p.advance()
			conditions = append(conditions, SQLStateConditionPrefix+code.Value)
		} else {
			if t.Value != "others" && len(errcodes.PLpgSQLConditionCodes(t.Value)) == 0 {
				return nil, &SyntaxError{Pos: t.Pos, NoPos: true, Code: "42704",
					Message: fmt.Sprintf("unrecognized exception condition \"%s\"", t.Value)}
			}
			conditions = append(conditions, t.Value)
		}
		if isWord(p.cur(), "or") {
			p.advance()
			continue
		}
		if _, err := p.expectKeyword(parser.KwThen); err != nil {
			return nil, err
		}
		return conditions, nil
	}
}

// parseStmtList parses zero-or-more statements terminated by one
// of the provided keywords. Does NOT consume the terminator.
func (p *bodyParser) parseStmtList(terminators ...parser.Keyword) ([]Stmt, error) {
	var stmts []Stmt
Loop:
	for {
		t := p.cur()
		if t.Kind == parser.TokenEOF {
			return nil, p.unexpected()
		}
		if t.Kind == parser.TokenKeyword {
			for _, term := range terminators {
				if t.Keyword == term {
					break Loop
				}
			}
		}
		stmt, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts, p.latest = append(stmts, stmt), t.Pos
	}
	return stmts, nil
}

// parseLoopBody parses `stmts END LOOP [label];` of a loop with a label or "" and with
// variables of its own.
func (p *bodyParser) parseLoopBody(label string, vars ...*Declaration) ([]Stmt, error) {
	defer p.enter(scope{label: label, loop: true, vars: vars})()
	body, err := p.parseStmtList(parser.KwEnd)
	if err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwLoop); err != nil {
		return nil, p.unexpected()
	}
	end := p.cur()
	if p.isPLVarNameToken(end) {
		p.advance()
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return body, p.checkEndLabel(label, end)
}

// checkEndLabel is check_labels for what follows END.
func (p *bodyParser) checkEndLabel(label string, end parser.Token) error {
	msg := ""
	switch {
	case !p.isPLVarNameToken(end) || end.Value == label:
		return nil
	case label == "":
		msg = fmt.Sprintf("end label \"%s\" specified for unlabeled block", end.Value)
	default:
		msg = fmt.Sprintf("end label \"%s\" differs from block's label \"%s\"", end.Value, label)
	}
	return &SyntaxError{Pos: end.Pos, Code: "42601", Message: msg}
}

// parseLabel reads `<<label>>`, if that is what follows.
func (p *bodyParser) parseLabel() (string, error) {
	if t := p.cur(); t.Kind != parser.TokenOperator || t.Value != "<<" {
		return "", nil
	}
	p.advance()
	if !p.isPLVarNameToken(p.cur()) {
		return "", p.unexpected()
	}
	if t := p.peek(1); t.Kind == parser.TokenSymbol && t.Value == "." {
		return "", p.unexpected()
	}
	label := p.advance().Value
	if t := p.cur(); t.Kind != parser.TokenOperator || t.Value != ">>" {
		return "", p.unexpected()
	}
	p.advance()
	return label, nil
}

// parseLabeled parses a block or a loop with a label.
func (p *bodyParser) parseLabeled() (Stmt, error) {
	label, err := p.parseLabel()
	if err != nil {
		return nil, err
	}
	t := p.cur()
	if t.Kind == parser.TokenKeyword {
		switch t.Keyword {
		case parser.KwLoop:
			return p.parseLoop(label)
		case parser.KwWhile:
			return p.parseWhile(label)
		case parser.KwFor:
			return p.parseFor(label)
		case parser.KwBegin, parser.KwDeclare:
			return p.parseNestedBlock(label)
		}
	}
	if isWord(t, "foreach") {
		return p.parseForeach(label)
	}
	return nil, p.unexpected()
}

func (p *bodyParser) parseStmt() (Stmt, error) {
	t := p.cur()
	switch {
	case t.Kind == parser.TokenOperator && t.Value == "<<":
		return p.parseLabeled()
	case p.isQuoted(t), t.Kind == parser.TokenParam:
		return p.parseAssign()
	// A keyword-named variable being assigned (`exists := ...`, and the
	// PL/pgSQL unreserved keywords: `return := return + 1`). pl_scanner.c
	// turns a declared name into T_DATUM and, for an unreserved keyword,
	// looks ahead for '=', ':=' or '[' (pl_scanner.c plpgsql_yylex, the
	// IDENTIFIER_LOOKUP_DECLARE/statement-start rule) before treating it as
	// a statement keyword. Checked first so RETURN/EXIT/... do not claim it.
	// M0095-0004i8.
	case t.Kind == parser.TokenKeyword && p.isPLVarNameToken(t) && assigns(p.peek(1)):
		return p.parseAssign()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwReturn:
		return p.parseReturn()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwCase:
		return p.parseCase()
	case isWord(t, "assert") && !p.identStartsAssignment():
		return p.parseAssert()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwIf:
		return p.parseIf()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop:
		return p.parseLoop("")
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwWhile:
		return p.parseWhile("")
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwFor:
		return p.parseFor("")
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwBegin || t.Keyword == parser.KwDeclare):
		return p.parseNestedBlock("")
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwPerform:
		return p.parsePerform()
	// `NULL;` — the no-op placeholder statement (e.g. an empty EXCEPTION
	// handler body). M0118-0009.
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwNull:
		nullTok := p.cur()
		p.advance() // consume NULL
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return &NullStmt{pos: nullTok.Pos}, nil
	// COMMIT; / ROLLBACK; — PL/pgSQL transaction control (non-atomic context
	// only). M0118-0008 (plpgsql-toast).
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwCommit || t.Keyword == parser.KwRollback):
		tok := p.cur()
		rollback := t.Keyword == parser.KwRollback
		p.advance() // consume COMMIT/ROLLBACK
		chain := false
		if p.acceptKeyword(parser.KwAnd) { // opt_transaction_chain
			if chain = !isWord(p.cur(), "no"); !chain {
				p.advance()
			}
			if !isWord(p.cur(), "chain") {
				return nil, p.unexpected()
			}
			p.advance()
		}
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return &TxControlStmt{pos: tok.Pos, Rollback: rollback, Chain: chain}, nil
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwExit || t.Keyword == parser.KwContinue):
		return p.parseExit()
	// SQL DML/DDL statements embedded in PL/pgSQL body. M0096-0012.
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwInsert ||
		t.Keyword == parser.KwUpdate || t.Keyword == parser.KwDelete ||
		t.Keyword == parser.KwSelect ||
		t.Keyword == parser.KwCreate ||
		t.Keyword == parser.KwDrop ||
		t.Keyword == parser.KwAlter):
		return p.parseSQLStmt()
	// Other SQL commands whose leading word goopg's lexer tokenises as a
	// keyword. None is a PL/pgSQL statement keyword, so pl_gram.y's
	// stmt_execsql takes each as T_WORD (MERGE as K_MERGE) and hands the
	// statement to the SQL parser — the same route as the bare-identifier arm
	// below (LOCK, NOTIFY, …). 2026-09-23.
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwTruncate ||
		t.Keyword == parser.KwAnalyze || t.Keyword == parser.KwVacuum ||
		t.Keyword == parser.KwReindex || t.Keyword == parser.KwCluster ||
		t.Keyword == parser.KwCopy || t.Keyword == parser.KwCheckpoint ||
		t.Keyword == parser.KwMerge || t.Keyword == parser.KwReset ||
		t.Keyword == parser.KwShow || t.Keyword == parser.KwPrepare ||
		t.Keyword == parser.KwDeallocate || t.Keyword == parser.KwValues ||
		t.Keyword == parser.KwWith ||
		t.Keyword == parser.KwCall):
		return p.parseSQLStmt()
	// EXECUTE expr [INTO var] [USING expr, ...]. M0100-0005.
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwExecute:
		return p.parseExecute()
	// RAISE [NOTICE|WARNING|ERROR|EXCEPTION] 'msg'. M0096-0012.
	case t.Kind == parser.TokenIdent && strings.EqualFold(t.Value, "raise"):
		return p.parseRaise()
	// GRANT / REVOKE embedded in a PL/pgSQL body. The main SQL lexer keeps
	// these as plain identifiers (no reserved keyword), so a bare `REVOKE
	// SELECT ON t FROM PUBLIC;` would otherwise fall through to parseAssign
	// and fail with "expected ':=' or '='". Route them to the embedded-SQL
	// path like INSERT/UPDATE/etc. (the main parser resolves them to a
	// CompatNoopStmt.ObjectACL). M0118-0009 (intra-grant-inplace perm 9).
	case t.Kind == parser.TokenIdent &&
		(strings.EqualFold(t.Value, "grant") || strings.EqualFold(t.Value, "revoke")):
		return p.parseSQLStmt()
	// SET [LOCAL|SESSION] name = value; — embedded SQL command, matching PG's
	// plpgsql grammar which treats SET as an ordinary stmt_execsql form (no
	// special-cased SET statement type; see pl_gram.y). Routes through the
	// same embedded-SQL path as GRANT/REVOKE above. M0134-0046.
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwSet:
		return p.parseSQLStmt()
	// GET [CURRENT | STACKED] DIAGNOSTICS … (pl_gram.y stmt_getdiag).
	// M0146-0081.
	case isWord(t, "foreach"):
		return p.parseForeach("")
	case isWord(t, "open") && !p.identStartsAssignment():
		return p.parseOpen()
	case (isWord(t, "fetch") || isWord(t, "move")) && !p.identStartsAssignment():
		return p.parseFetch()
	case isWord(t, "close") && !p.identStartsAssignment():
		return p.parseClose()
	case t.Kind == parser.TokenIdent && strings.EqualFold(t.Value, "get") && !p.identStartsAssignment():
		return p.parseGetDiag()
	case t.Kind == parser.TokenIdent:
		// Stage A 4b: bare identifier at statement start.
		// Handle: ident := value (assignment)
		// Handle: ident.field = value (record field, treated as no-op expr for trigger OLD)
		// Handle: ident.field.* (expansion — treated as SQL stmt)
		//
		// pl_gram.y stmt_execsql's T_WORD arm: a word that is not followed by
		// `=`, `:=`, `[` or `.` is not an assignment target at all — the
		// statement is plain SQL handed to make_execsql_stmt (LOCK TABLE,
		// NOTIFY, … whatever the main grammar accepts). Only the four
		// assignment-shaped continuations go to parseAssign.
		if !p.identStartsAssignment() {
			return p.parseSQLStmt()
		}
		return p.parseAssign()
	case t.Kind == parser.TokenKeyword && !plReservedKeywords[t.Value] && (!plUnreservedKeywords[t.Value] || t.Value == "do"):
		return p.parseSQLStmt()
	}
	return nil, p.unexpected()
}

// parseNestedBlock parses a block that is a statement. M0097-0003.
func (p *bodyParser) parseNestedBlock(label string) (*Block, error) {
	block, err := p.parseBlock(label)
	if err == nil && !p.acceptSymbol(";") {
		err = p.unexpected()
	}
	return block, err
}

func (p *bodyParser) parseLoop(label string) (*LoopStmt, error) {
	s := &LoopStmt{pos: p.advance().Pos, Label: label}
	var err error
	s.Body, err = p.parseLoopBody(label)
	return s, err
}

// parseWhile parses `WHILE cond LOOP stmts END LOOP ;`.
func (p *bodyParser) parseWhile(label string) (*WhileStmt, error) {
	s := &WhileStmt{pos: p.advance().Pos, Label: label}
	var err error
	if s.Cond, err = p.scanExprToKeyword(parser.KwLoop); err != nil {
		return nil, err
	}
	p.advance() // LOOP
	s.Body, err = p.parseLoopBody(label)
	return s, err
}

// parseCase parses stmt_case.
func (p *bodyParser) parseCase() (*CaseStmt, error) {
	s := &CaseStmt{pos: p.advance().Pos}
	when := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwWhen }
	then := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwThen }
	var err error
	if !when(p.cur()) {
		if s.Test, err = p.scanExprTo("WHEN", when); err != nil {
			return nil, err
		}
		p.cases++
		n := p.cases + len(p.declared)
		if p.outer != nil {
			n += p.outer.Params
		}
		s.Var = fmt.Sprintf("__Case__Variable_%d__", n) // about the number that PostgreSQL gives
	}
	for when(p.cur()) {
		p.advance()
		var w CaseWhen
		before, after := "", ""
		if s.Test != nil {
			before, after = "\""+s.Var+"\" IN (", ")"
		}
		if w.Cond, err = p.scanExprIn("THEN", before, after, then); err != nil {
			return nil, err
		}
		p.advance() // THEN
		if w.Then, err = p.parseStmtList(parser.KwWhen, parser.KwElse, parser.KwEnd); err != nil {
			return nil, err
		}
		s.Whens = append(s.Whens, w)
	}
	if s.HasElse = p.acceptKeyword(parser.KwElse); s.HasElse {
		if s.Else, err = p.parseStmtList(parser.KwEnd); err != nil {
			return nil, err
		}
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwCase); err != nil {
		return nil, err
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return s, nil
}

// parseAssert parses stmt_assert.
func (p *bodyParser) parseAssert() (*AssertStmt, error) {
	s := &AssertStmt{pos: p.advance().Pos}
	symbol := func(t parser.Token, v string) bool { return t.Kind == parser.TokenSymbol && t.Value == v }
	var err error
	s.Cond, err = p.scanExprTo(", or ;", func(t parser.Token) bool { return symbol(t, ",") || symbol(t, ";") })
	if err != nil {
		return nil, err
	}
	if p.acceptSymbol(",") {
		if s.Message, err = p.scanExprToSemicolon(); err != nil {
			return nil, err
		}
	}
	p.advance() // ;
	return s, nil
}

// dotDotBeforeLoop reports whether a `..` range separator appears at paren
// depth 0 before the LOOP keyword that closes a FOR control clause. It is a
// pure lookahead — p.idx is not moved.
func (p *bodyParser) dotDotBeforeLoop() bool {
	depth := 0
	for i := p.idx; i < len(p.tokens); i++ {
		t := p.tokens[i]
		switch {
		case t.Kind == parser.TokenSymbol && t.Value == "(":
			depth++
		case t.Kind == parser.TokenSymbol && t.Value == ")":
			depth--
		case depth == 0 && t.Kind == parser.TokenOperator && t.Value == "..":
			return true
		case depth == 0 && t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop:
			return false
		}
	}
	return false
}

// parseFor parses FOR loops: integer-range (`FOR var IN low..high`)
// or query-based (`FOR rec IN SELECT ...`). M0097-0012 extended.
func (p *bodyParser) parseFor(label string) (Stmt, error) {
	forTok, err := p.expectKeyword(parser.KwFor)
	if err != nil {
		return nil, err
	}
	varPos := p.cur().Pos
	vars, positions := p.nameList()
	if vars == nil {
		return nil, p.unexpected()
	}
	if _, err := p.expectKeyword(parser.KwIn); err != nil {
		return nil, err
	}
	targets := make([]string, len(vars))
	if len(vars) > 1 {
		for i, names := range vars {
			if targets[i], err = p.targetName(positions[i], names); err != nil {
				return nil, err
			}
		}
	}
	if d, used := p.cursorHere(); d != nil {
		return p.parseForCursor(forTok.Pos, label, vars, varPos, d, used)
	}
	isReverse := p.acceptKeyword(parser.KwReverse)

	// As in for_control of pl_gram.y: whatever has no `..` before LOOP is a query.
	execute := p.cur().Kind == parser.TokenKeyword && p.cur().Keyword == parser.KwExecute
	if execute || !p.dotDotBeforeLoop() {
		if isReverse && !execute {
			return nil, &SyntaxError{Pos: varPos, Code: "42601", Message: "cannot specify REVERSE in query FOR loop"}
		}
		loop := &ForSelectStmt{pos: forTok.Pos, Label: label}
		if len(vars) == 1 {
			if d, _ := p.variable(vars[0]); d == nil && p.outer != nil {
				return nil, &SyntaxError{Pos: varPos, Code: "42601",
					Message: "loop variable of loop over rows must be a record variable or list of scalar variables"}
			}
			if targets[0], err = p.targetName(varPos, vars[0]); err != nil {
				return nil, err
			}
		}
		loop.Targets = targets
		atLoop := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop }
		if execute {
			loop.Execute = &ExecuteStmt{pos: p.advance().Pos}
			using := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwUsing }
			if loop.Execute.Query, err = p.scanExprTo("LOOP or USING", func(t parser.Token) bool { return atLoop(t) || using(t) }); err != nil {
				return nil, err
			}
			if using(p.cur()) {
				if loop.Execute.Using, err = p.usingArgs(", or LOOP", atLoop); err != nil {
					return nil, err
				}
			}
		} else {
			start, sql, err := p.scanSQL("LOOP", true, atLoop)
			if err != nil {
				return nil, err
			}
			loop.SQL = sql
			p.queries = append(p.queries, Query{Text: sql, Pos: start})
		}
		if _, err := p.expectKeyword(parser.KwLoop); err != nil {
			return nil, err
		}
		loop.Body, err = p.parseLoopBody(label)
		return loop, err
	}
	if len(vars) > 1 {
		return nil, &SyntaxError{Pos: varPos, Code: "42601", Message: "integer FOR loop must have only one target variable"}
	}

	// Integer-range FOR: FOR var IN [REVERSE] lower..upper [BY step] LOOP.
	lower, err := p.scanExprTo("LOOP", func(t parser.Token) bool {
		return t.Kind == parser.TokenOperator && t.Value == ".."
	})
	if err != nil {
		return nil, err
	}
	p.advance() // ..
	upper, err := p.scanExprTo("LOOP", func(t parser.Token) bool {
		return t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwLoop || t.Keyword == parser.KwBy)
	})
	if err != nil {
		return nil, err
	}
	var step parser.Expr
	if p.acceptKeyword(parser.KwBy) {
		step, err = p.scanExprToKeyword(parser.KwLoop)
		if err != nil {
			return nil, err
		}
	}
	p.advance() // LOOP
	// The loop has a variable of its own.
	body, err := p.parseLoopBody(label, &Declaration{Name: vars[0][0], Type: parser.ColumnType{Name: "int4"}})
	if err != nil {
		return nil, err
	}
	return &ForStmt{
		pos:     forTok.Pos,
		Label:   label,
		Var:     vars[0][0],
		Reverse: isReverse,
		Lower:   lower,
		Upper:   upper,
		Step:    step,
		Body:    body,
	}, nil
}

// parsePerform parses `PERFORM query ;`.
//
// PostgreSQL executes the text after PERFORM as `SELECT <query>` (so it may be
// a full query with FROM/WHERE, not only a scalar expression) and sets FOUND.
// We capture the raw source up to the terminating ';' and, when it happens to
// parse as a plain expression (the common `PERFORM foo()` case), also keep the
// parsed Expr for the scalar fast path. M0118-0009 (design 0118-0097).
func (p *bodyParser) parsePerform() (*PerformStmt, error) {
	perfTok, err := p.expectKeyword(parser.KwPerform)
	if err != nil {
		return nil, err
	}
	if isSemicolon(p.cur()) {
		p.advance()
		return &PerformStmt{pos: perfTok.Pos}, nil // SELECT without columns
	}
	start, raw, err := p.scanSQL(";", false, isSemicolon)
	if err != nil {
		return nil, err
	}
	p.advance() // ;
	p.queries = append(p.queries, Query{Text: raw, Pos: start, Select: true})
	stmt := &PerformStmt{pos: perfTok.Pos, Query: raw}
	// Scalar fast path: keep the parsed expression when the source is a plain
	// expression. A query form (FROM/WHERE/…) fails ParseExpr and is executed
	// as SQL by the runtime via Query.
	if expr, perr := parser.ParseExpr(raw); perr == nil {
		stmt.Expr = expr
	}
	return stmt, nil
}

// getDiagItems lists the GET DIAGNOSTICS items (pl_gram.y getdiag_item) and
// whether each is a stacked-only (true) or current-only (false) item.
// PG_CONTEXT is valid in both forms and is listed separately.
var getDiagItems = map[string]bool{
	"ROW_COUNT":            false,
	"PG_ROUTINE_OID":       false,
	"PG_EXCEPTION_CONTEXT": true,
	"PG_EXCEPTION_DETAIL":  true,
	"PG_EXCEPTION_HINT":    true,
	"RETURNED_SQLSTATE":    true,
	"COLUMN_NAME":          true,
	"CONSTRAINT_NAME":      true,
	"PG_DATATYPE_NAME":     true,
	"MESSAGE_TEXT":         true,
	"TABLE_NAME":           true,
	"SCHEMA_NAME":          true,
}

// parseGetDiag parses `GET [CURRENT | STACKED] DIAGNOSTICS target {= | :=}
// item [, …] ;` and checks each item against the area, as pl_gram.y's
// stmt_getdiag does. M0146-0081.
func (p *bodyParser) parseGetDiag() (*GetDiagStmt, error) {
	getTok := p.advance() // consume GET
	stmt := &GetDiagStmt{pos: getTok.Pos}
	if t := p.cur(); t.Kind == parser.TokenIdent || t.Kind == parser.TokenKeyword {
		switch strings.ToLower(t.Value) {
		case "current":
			p.advance()
		case "stacked":
			stmt.Stacked = true
			p.advance()
		}
	}
	if t := p.cur(); !strings.EqualFold(t.Value, "diagnostics") {
		return nil, p.unexpected()
	}
	p.advance() // consume DIAGNOSTICS
	for {
		target := p.cur()
		names := p.dottedName()
		if names == nil {
			return nil, p.unexpected()
		}
		to, err := p.targetName(target.Pos, names)
		if err != nil {
			return nil, err
		}
		if op := p.cur(); !assigns(op) || op.Value == "[" {
			return nil, p.unexpected()
		}
		p.advance()
		itemTok := p.cur()
		item := strings.ToUpper(itemTok.Value)
		stackedOnly, known := getDiagItems[item]
		if item != "PG_CONTEXT" {
			if !known || (itemTok.Kind != parser.TokenIdent && itemTok.Kind != parser.TokenKeyword) {
				return nil, p.yyerror(itemTok, "unrecognized GET DIAGNOSTICS item")
			}
			if stackedOnly && !stmt.Stacked {
				return nil, &SyntaxError{Pos: getTok.Pos, Code: "42601", Message: fmt.Sprintf("diagnostics item %s is not allowed in GET CURRENT DIAGNOSTICS", item)}
			}
			if !stackedOnly && stmt.Stacked {
				return nil, &SyntaxError{Pos: getTok.Pos, Code: "42601", Message: fmt.Sprintf("diagnostics item %s is not allowed in GET STACKED DIAGNOSTICS", item)}
			}
		}
		p.advance()
		stmt.Items = append(stmt.Items, GetDiagItem{Target: to, Item: item})
		if p.acceptSymbol(",") {
			continue
		}
		break
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return stmt, nil
}

// parseExit parses `EXIT|CONTINUE [label] [WHEN cond];`.
func (p *bodyParser) parseExit() (Stmt, error) {
	tok := p.advance()
	isExit := tok.Keyword == parser.KwExit
	labelTok, label := p.cur(), ""
	if p.isPLVarNameToken(labelTok) {
		label = p.advance().Value
	}
	var cond parser.Expr
	if p.acceptKeyword(parser.KwWhen) {
		var err error
		if cond, err = p.scanExprToSemicolon(); err != nil {
			return nil, err
		}
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	msg, pos := "", labelTok.Pos
	if label != "" {
		msg = fmt.Sprintf("there is no label \"%s\" attached to any block or loop enclosing this statement", label)
		for _, s := range slices.Backward(p.scopes) {
			if s.label == label {
				if msg = ""; !s.loop && !isExit {
					msg = fmt.Sprintf("block label \"%s\" cannot be used in CONTINUE", label)
				}
				break
			}
		}
	} else if !slices.ContainsFunc(p.scopes, func(s scope) bool { return s.loop }) {
		if pos, msg = tok.Pos, "CONTINUE cannot be used outside a loop"; isExit {
			msg = "EXIT cannot be used outside a loop, unless it has a label"
		}
	}
	if msg != "" {
		return nil, &SyntaxError{Pos: pos, Code: "42601", Message: msg}
	}
	if isExit {
		return &ExitStmt{pos: tok.Pos, Label: label, Cond: cond}, nil
	}
	return &ContinueStmt{pos: tok.Pos, Label: label, Cond: cond}, nil
}

// parseIf parses `IF cond THEN stmts [ ELSIF cond THEN stmts ]* [ ELSE stmts ] END IF ;`.
func (p *bodyParser) parseIf() (*IfStmt, error) {
	ifTok, err := p.expectKeyword(parser.KwIf)
	if err != nil {
		return nil, err
	}
	cond, err := p.scanExprToKeyword(parser.KwThen)
	if err != nil {
		return nil, err
	}
	p.advance() // THEN
	thenStmts, err := p.parseStmtList(parser.KwElsif, parser.KwElseif, parser.KwElse, parser.KwEnd)
	if err != nil {
		return nil, err
	}
	ifStmt := &IfStmt{pos: ifTok.Pos, Cond: cond, Then: thenStmts}
	for {
		t := p.cur()
		if t.Kind != parser.TokenKeyword || (t.Keyword != parser.KwElsif && t.Keyword != parser.KwElseif) {
			break
		}
		elsifPos := p.advance().Pos
		elsifCond, err := p.scanExprToKeyword(parser.KwThen)
		if err != nil {
			return nil, err
		}
		p.advance() // THEN
		elsifThen, err := p.parseStmtList(parser.KwElsif, parser.KwElseif, parser.KwElse, parser.KwEnd)
		if err != nil {
			return nil, err
		}
		ifStmt.Elsifs = append(ifStmt.Elsifs, &Elsif{pos: elsifPos, Cond: elsifCond, Then: elsifThen})
	}
	if p.acceptKeyword(parser.KwElse) {
		elseStmts, err := p.parseStmtList(parser.KwEnd)
		if err != nil {
			return nil, err
		}
		ifStmt.Else = elseStmts
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, p.unexpected()
	}
	if _, err := p.expectKeyword(parser.KwIf); err != nil {
		return nil, p.unexpected()
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return ifStmt, nil
}

// scanExprToKeyword reads an expression that ends before the keyword term.
func (p *bodyParser) scanExprToKeyword(term parser.Keyword) (parser.Expr, error) {
	return p.scanExprTo(strings.ToUpper(string(term)), func(t parser.Token) bool {
		return t.Kind == parser.TokenKeyword && t.Keyword == term
	})
}

// scanExprToSemicolon reads an expression that ends before a semicolon.
func (p *bodyParser) scanExprToSemicolon() (parser.Expr, error) {
	return p.scanExprTo(";", isSemicolon)
}

func isSemicolon(t parser.Token) bool { return t.Kind == parser.TokenSymbol && t.Value == ";" }

// scanExprTo reads an expression up to a token for which stop is true. expected describes
// these for an error.
func (p *bodyParser) scanExprTo(expected string, stop func(parser.Token) bool) (parser.Expr, error) {
	return p.scanExprIn(expected, "", "", stop)
}

// scanExprIn is scanExprTo for an expression that is before, the text and after.
func (p *bodyParser) scanExprIn(expected, before, after string, stop func(parser.Token) bool) (parser.Expr, error) {
	start, text, err := p.scanSQL(expected, true, stop)
	if err != nil {
		return nil, err
	}
	text = before + text + after
	expr, moved, err := parsePLExpr(text)
	if err != nil {
		return nil, p.exprError(start-len(before), len(text)-len(after), err)
	}
	if p.sources == nil {
		p.sources = map[parser.Expr]Source{}
	}
	p.sources[expr] = Source{Text: text, Offset: -moved, Query: moved > 0}
	return expr, nil
}

// scanSQL is read_sql_construct: the text of an expression or a statement, where it starts,
// and the errors for one that is not there or does not end.
func (p *bodyParser) scanSQL(expected string, isExpr bool, stop func(parser.Token) bool) (start int, text string, err error) {
	start = p.cur().Pos
	depth := 0
	for ; depth != 0 || !stop(p.cur()); p.advance() {
		t := p.cur()
		if t.Kind == parser.TokenEOF || isSemicolon(t) {
			if depth != 0 {
				return 0, "", p.yyerror(t, "mismatched parentheses")
			}
			if t.Kind == parser.TokenEOF && strings.Count(expected, " or ") < 2 { // it ends the text and is then no token that can follow
				msg := "syntax error"
				if strings.TrimSpace(p.src[start:]) == "" {
					if msg = "missing SQL statement"; isExpr {
						msg = "missing expression"
					}
				}
				return 0, "", p.yyerror(t, msg)
			}
			kind := "statement"
			if isExpr {
				kind = "expression"
			}
			return 0, "", &SyntaxError{Pos: t.Pos, Code: "42601", Message: fmt.Sprintf("missing \"%s\" at end of SQL %s", expected, kind)}
		}
		if t.Kind == parser.TokenSymbol || t.Kind == parser.TokenOperator {
			switch t.Value {
			case "(", "[":
				depth++
			case ")", "]":
				if depth--; depth < 0 {
					return 0, "", p.yyerror(t, "mismatched parentheses")
				}
			}
		}
	}
	if p.cur().Pos > start {
		text = p.src[start:p.end(p.tokens[p.idx-1])]
	} else {
		if isExpr {
			return 0, "", p.yyerror(p.cur(), "missing expression")
		}
		return 0, "", p.yyerror(p.cur(), "missing SQL statement")
	}
	return start, text, nil
}

// parseDeclSection parses one-or-more declarations terminated by
// the `BEGIN` keyword. Empty DECLARE sections (the bare `DECLARE
// BEGIN END` form) are upstream-legal but useless; we accept them
// since the alternative is a special-case lookahead the future
// label-prefix parser would have to undo anyway.
func (p *bodyParser) parseDeclSection(label string) ([]*Declaration, error) {
	defer p.enter(scope{label: label})()
	own := &p.scopes[len(p.scopes)-1]
	var decls []*Declaration
	for {
		if p.cur().Kind == parser.TokenKeyword && p.cur().Keyword == parser.KwBegin {
			return decls, nil
		}
		if p.acceptKeyword(parser.KwDeclare) {
			continue // allowed and useless
		}
		at := p.cur()
		if label, err := p.parseLabel(); err != nil {
			return nil, err
		} else if label != "" {
			return nil, &SyntaxError{Pos: at.Pos, Code: "42601", Message: "block label must be placed before DECLARE, not after"}
		}
		name := p.cur()
		if slices.ContainsFunc(decls, func(d *Declaration) bool { return d.Name == name.Value }) {
			return nil, p.yyerror(name, "duplicate declaration")
		}
		d, err := p.parseDeclaration()
		if err != nil {
			return nil, err
		}
		decls = append(decls, d)
		own.vars = decls
	}
}

// plReservedKeywords is pl_reserved_kwlist.h: the only words PL/pgSQL's
// scanner refuses as a variable name. Every other word -- an SQL keyword
// such as EXISTS, or a PL/pgSQL unreserved keyword -- is a T_WORD or an
// unreserved_keyword, both of which pl_gram.y decl_varname accepts.
var plReservedKeywords = map[string]bool{
	"all": true, "begin": true, "by": true, "case": true, "declare": true,
	"else": true, "end": true, "execute": true, "for": true, "foreach": true,
	"from": true, "if": true, "in": true, "into": true, "loop": true,
	"not": true, "null": true, "or": true, "strict": true, "then": true,
	"to": true, "using": true, "when": true, "while": true,
}

// isQuoted reports whether tok is a quoted name, which is never a keyword.
func (p *bodyParser) isQuoted(tok parser.Token) bool {
	return tok.Kind == parser.TokenIdent && tok.Pos >= 0 && tok.Pos < len(p.src) &&
		(p.src[tok.Pos] == '"' || strings.HasPrefix(p.src[tok.Pos:], `U&"`) || strings.HasPrefix(p.src[tok.Pos:], `u&"`))
}

// isPLVarNameToken reports whether tok can name a PL/pgSQL variable
// (decl_varname): a quoted identifier, or any unquoted word that is not
// PL/pgSQL-reserved. goopg's SQL lexer leaves some reserved PL/pgSQL words
// (STRICT, LOOP, ...) as plain identifiers, so the check covers both kinds.
func (p *bodyParser) isPLVarNameToken(tok parser.Token) bool {
	if tok.Kind != parser.TokenIdent && tok.Kind != parser.TokenKeyword {
		return false
	}
	return p.isQuoted(tok) || !plReservedKeywords[strings.ToLower(tok.Value)]
}

// parseDeclaration parses
// `varname [CONSTANT] type [NOT NULL] [{DEFAULT | := | =} expr];`.
func (p *bodyParser) parseDeclaration() (*Declaration, error) {
	if !p.isPLVarNameToken(p.cur()) {
		return nil, p.unexpected()
	}
	nameTok := p.advance()
	d := &Declaration{pos: nameTok.Pos, Name: nameTok.Value}
	p.latest = d.pos
	if isWord(p.cur(), "alias") && !p.isQuoted(p.cur()) && p.peek(1).Kind == parser.TokenKeyword && p.peek(1).Keyword == parser.KwFor {
		return d, p.parseAlias(d)
	}
	if p.atCursor() {
		return d, p.parseCursor(d)
	}
	if isWord(p.cur(), "constant") && !p.isQuoted(p.cur()) {
		p.advance()
		d.Constant = true
	}
	err := p.declaredType(d)
	if err != nil {
		return nil, err
	}
	if isWord(p.cur(), "collate") && !p.isQuoted(p.cur()) {
		d.CollatePos = p.advance().Pos
		for {
			t := p.cur()
			if !isLabel(t) {
				return nil, p.unexpected()
			}
			p.advance()
			d.Collate.Schema, d.Collate.Name = d.Collate.Name, t.Value
			if !p.acceptSymbol(".") {
				break
			}
		}
	}
	notNullPos := p.cur().Pos
	if p.acceptKeyword(parser.KwNot) {
		if _, err := p.expectKeyword(parser.KwNull); err != nil {
			return nil, err
		}
		d.NotNull = true
	}
	// Both end at the next top-level `;`.
	if t := p.cur(); t.Kind == parser.TokenKeyword && t.Keyword == parser.KwDefault ||
		t.Kind == parser.TokenOperator && (t.Value == ":=" || t.Value == "=") {
		p.advance()
		if d.Default, err = p.scanExprToSemicolon(); err != nil {
			return nil, err
		}
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	if d.NotNull && d.Default == nil {
		return nil, &SyntaxError{Pos: notNullPos, Code: "22004",
			Message: fmt.Sprintf("variable \"%s\" must have a default value, since it's declared NOT NULL", d.Name)}
	}
	return d, nil
}

// declaredType reads the type of d (decl_datatype).
func (p *bodyParser) declaredType(d *Declaration) (err error) {
	d.typePos = p.cur().Pos
	if d.TypeOf, d.IsRow = p.typeOf(); d.TypeOf != nil {
		isArray := p.arrayDecoration()
		if v, used := p.variable(d.TypeOf); used == len(d.TypeOf) && !d.IsRow {
			switch {
			case v.outer:
				d.TypeOf = []string{v.Name}
			case v.AliasFor != nil:
				d.TypeOf = v.AliasFor
			default:
				d.Type, d.TypeOf, d.IsRow = v.Type, v.TypeOf, v.IsRow
			}
		}
		d.Type.IsArray = d.Type.IsArray || isArray
	} else if d.Type, err = p.parseTypeRef(); err != nil {
		return err
	}
	p.declared = append(p.declared, d)
	return nil
}

// parseAlias parses the rest of `name ALIAS FOR variable;`.
func (p *bodyParser) parseAlias(d *Declaration) error {
	p.advance()
	p.advance()
	pos := p.cur().Pos
	d.typePos = pos
	if t := p.cur(); t.Kind == parser.TokenParam {
		d.AliasFor = []string{"$" + strings.TrimPrefix(t.Value, "$")}
		p.advance()
	} else {
		for p.isPLVarNameToken(p.cur()) || len(d.AliasFor) > 0 && isLabel(p.cur()) {
			d.AliasFor = append(d.AliasFor, p.advance().Value)
			if len(d.AliasFor) == 3 || !p.acceptSymbol(".") {
				break
			}
		}
		if d.AliasFor == nil {
			return p.unexpected()
		}
	}
	if !p.acceptSymbol(";") {
		return p.unexpected()
	}
	v, _ := p.variable(d.AliasFor)
	if v == nil && p.outer != nil {
		return &SyntaxError{Pos: pos, Code: "42704", Message: fmt.Sprintf("variable \"%s\" does not exist", strings.Join(d.AliasFor, "."))}
	}
	d.alias = v
	p.declared = append(p.declared, d)
	return nil
}

// Alias is the variable declared in the body that AliasFor means, else nil.
func (d *Declaration) Alias() *Declaration { return d.alias }

// parseAssign parses `target := value;` or `target = value;`.
// Also handles `ident.field = expr;` — for `NEW.field` this is a real
// assignment to the trigger's new-row column (BEFORE triggers in PG can
// rewrite NEW.*); for `OLD.field` it is a no-op (OLD is immutable).
// M0096-0012; NEW-write path added M0100-0005p.
func (p *bodyParser) parseAssign() (Stmt, error) {
	nameTok := p.cur()
	begin := p.idx
	names := p.dottedName()
	name, err := p.targetName(nameTok.Pos, names)
	if err != nil {
		return nil, err
	}
	if _, used := p.variable(names); used == 2 {
		p.idx = begin + 3
		name = LabeledName(names[0], names[1])
	} else {
		p.idx, name = begin+1, names[0]
	}
	// Handle dotted target: `ident.field ...`.
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "." {
		return p.parseDottedExprStmt(nameTok, name)
	}
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "[" {
		return p.parsePartAssign(nameTok, name, p.cur().Pos)
	}
	isAssign := false
	if p.cur().Kind == parser.TokenOperator && p.cur().Value == ":=" {
		isAssign = true
	} else if t := p.cur(); assigns(t) && t.Value == "=" {
		// The lexer emits '=' as TokenOperator; accept both to be safe.
		isAssign = true
	}
	if !isAssign {
		return nil, p.unexpected()
	}
	p.advance() // := or =
	expr, err := p.scanExprToSemicolon()
	if err != nil {
		return nil, err
	}
	p.assigned(nameTok.Pos, expr)
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return &AssignStmt{pos: nameTok.Pos, Target: name, Value: expr}, nil
}

// parseDottedExprStmt parses `ident.field [= expr] ;`.
// For `NEW.field := expr` in trigger context this produces a real
// assignment that targets the injected `_new_<field>` frame variable
// (BEFORE triggers in PG can rewrite NEW.*). For `OLD.field = ...` and
// any other prefix it is a no-op (OLD is immutable; record types are not
// supported in v0). M0096-0012; NEW-write path added M0100-0005p.
func (p *bodyParser) parseDottedExprStmt(nameTok parser.Token, prefix string) (Stmt, error) {
	pos, dot := nameTok.Pos, p.cur().Pos
	// Consume the '.' then the field identifier.
	p.advance() // '.'
	if !isLabel(p.cur()) {
		return nil, p.unexpected()
	}
	field := p.advance().Value
	if v := p.cur().Value; p.cur().Kind == parser.TokenSymbol && (v == "[" || v == ".") {
		return p.parsePartAssign(nameTok, prefix, dot)
	}
	// `NEW.<field> := <expr>` / `OLD.<field> := <expr>` (or `=` form) —
	// capture the RHS expression so the assignment actually fires at
	// runtime. NEW.<col> mutation feeds INSERT/UPDATE row routing (see
	// M0100-0005p); OLD.<col> mutation feeds BEFORE DELETE trigger bodies
	// that subsequently read OLD.* in embedded SQL (M0100-0005aa,
	// partition-key-update-4.spec).  Both `:=` and `=` are tokenised as
	// TokenOperator by the SQL lexer (see internal/parser/lexer.go).
	isAssign := false
	if p.cur().Kind == parser.TokenOperator && (p.cur().Value == ":=" || p.cur().Value == "=") {
		isAssign = true
	}
	if isAssign && (prefix == "new" || prefix == "old") {
		p.advance() // := or =
		expr, err := p.scanExprToSemicolon()
		if err != nil {
			return nil, err
		}
		p.assigned(pos, expr)
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return &AssignStmt{pos: pos, Target: "_" + prefix + "_" + field, Value: expr}, nil
	}
	// Composite type field assignment: varName.fieldName := expr
	// Emit as AssignStmt with target "varname\x00fieldname" so the runtime
	// can distinguish it from a plain variable assignment. M0097-composite.
	if isAssign && prefix != "new" && prefix != "old" {
		p.advance() // consume ':=' or '='
		expr, err := p.scanExprToSemicolon()
		if err != nil {
			return nil, err
		}
		p.assigned(pos, expr)
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return &AssignStmt{pos: pos, Target: prefix + "\x00" + field, Value: expr}, nil
	}
	return nil, p.unexpected()
}

// parsePartAssign parses the rest of `x[1].f := value;`, in which the path to the part
// starts at the offset from.
func (p *bodyParser) parsePartAssign(nameTok parser.Token, target string, from int) (Stmt, error) {
	depth, end := 0, from
	for ; ; p.advance() {
		t := p.cur()
		if t.Kind == parser.TokenEOF || t.Kind == parser.TokenSymbol && t.Value == ";" {
			return nil, p.unexpected()
		}
		switch t.Value {
		case "[", "(":
			if t.Kind == parser.TokenSymbol {
				depth++
			}
		case "]", ")":
			if t.Kind == parser.TokenSymbol {
				depth--
			}
		}
		if t.Kind == parser.TokenOperator && depth == 0 && (t.Value == ":=" || t.Value == "=") {
			break
		}
	}
	// The path is that of an assignment in SQL.
	const prefix = "UPDATE x SET x"
	stmts, err := parser.Parse(prefix + p.src[from:p.cur().Pos] + " = NULL")
	if err != nil {
		return nil, p.errAt(from, "invalid assignment target: %v", err)
	}
	path := stmts[0].(*parser.UpdateStmt).Set[0].Path
	defer func() {
		text := strings.TrimSpace(p.src[nameTok.Pos:end])
		at := Source{Text: text, Offset: from - len(prefix) - nameTok.Pos, Assign: true}
		for _, step := range path {
			if step.Subscript != nil {
				p.sources[step.Subscript.Index], p.sources[step.Subscript.Upper] = at, at
			}
		}
	}()
	p.advance() // := or =
	value, err := p.scanExprToSemicolon()
	if err != nil {
		return nil, err
	}
	p.assigned(nameTok.Pos, value)
	end = p.cur().Pos
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	if (target == "new" || target == "old") && path[0].Field != "" {
		target, path = "_"+target+"_"+path[0].Field, path[1:]
	}
	return &PartAssignStmt{pos: nameTok.Pos, Target: target, Path: path, Value: value}, nil
}

// parseSQLStmt captures an embedded SQL statement (INSERT / UPDATE / DELETE /
// SELECT) up to the trailing `;` and stores it verbatim. M0096-0012.
//
// A leading `SELECT` is special-cased: PL/pgSQL reinterprets a top-level
// `INTO [STRICT] target[, target...]` clause as variable assignment rather than
// SQL's CREATE-TABLE-AS spelling. When such a clause is found, the INTO clause
// is stripped from the query text and a *SelectIntoStmt is returned so the
// executor binds the first result row to the named variable(s). M0118-0008.
func (p *bodyParser) parseSQLStmt() (Stmt, error) {
	startPos := p.cur().Pos
	// A WITH-led query takes the same PL/pgSQL INTO clause as a SELECT
	// (`WITH x AS (…) SELECT count(*) INTO n FROM x`; pl_gram.y
	// make_execsql_stmt recognises INTO in any command). Before M0146-0072
	// only a leading SELECT did, so the INTO target was substituted as a
	// variable and the statement failed `syntax error at or near "NULL"`.
	first := p.cur()
	isSelect := first.Kind == parser.TokenKeyword && (first.Keyword == parser.KwSelect || first.Keyword == parser.KwWith)
	// INSERT / UPDATE / DELETE / MERGE take the INTO clause after their
	// RETURNING list (`INSERT … RETURNING * INTO x`). The statement used to
	// run as plain SQL with the INTO left in, so x was never bound
	// (M0146-0080).
	isDML := first.Kind == parser.TokenKeyword && (first.Keyword == parser.KwInsert ||
		first.Keyword == parser.KwUpdate || first.Keyword == parser.KwDelete || first.Keyword == parser.KwMerge)
	sawReturning := false
	var prev parser.Token
	depth := 0
	intoByteStart := -1 // byte offset of the INTO token (once found)
	targetsEndByte := -1
	var targets []string
	strict := false
	routine, blocks := p.createsRoutine(), 0 // only there do BEGIN and END count
	for p.cur().Kind != parser.TokenEOF {
		t := p.cur()
		if routine && depth == 0 {
			switch {
			case isWord(t, "begin"), isWord(t, "case"):
				blocks++
			case isWord(t, "end") && blocks > 0:
				blocks--
			}
		}
		if t.Kind == parser.TokenSymbol && t.Value == "(" {
			depth++
		} else if t.Kind == parser.TokenSymbol && t.Value == ")" {
			depth--
		} else if isDML && depth == 0 && t.Kind == parser.TokenKeyword && t.Keyword == parser.KwReturning {
			sawReturning = true
			prev = t
			p.advance()
			continue
		} else if (isSelect || (isDML && sawReturning)) && depth == 0 && intoByteStart < 0 &&
			t.Kind == parser.TokenKeyword && t.Keyword == parser.KwInto &&
			// `INSERT INTO` / `MERGE INTO` inside a WITH-led command are the
			// main grammar's INTO, not a variables clause (make_execsql_stmt
			// skips INTO right after INSERT or MERGE).
			!(prev.Kind == parser.TokenKeyword && (prev.Keyword == parser.KwInsert || prev.Keyword == parser.KwMerge)) {
			// Top-level INTO clause: capture its byte span and parse the
			// target variable list, then resume scanning for `;` from the
			// token that ends the list (e.g. FROM).
			intoByteStart = t.Pos
			p.advance() // consume INTO
			var err error
			if targets, strict, err = p.intoTargets(); err != nil {
				return nil, err
			}
			targetsEndByte = p.cur().Pos
			if t := p.cur(); isWord(t, "into") {
				return nil, p.yyerror(t, "INTO specified more than once")
			}
			continue // re-enter loop without the trailing advance below
		} else if t.Kind == parser.TokenSymbol && t.Value == ";" && depth == 0 && blocks == 0 {
			endPos := t.Pos
			p.advance() // consume `;`
			if intoByteStart >= 0 && len(targets) > 0 {
				if targetsEndByte < 0 || targetsEndByte > endPos {
					targetsEndByte = endPos
				}
				// As make_execsql_stmt does, so that positions stay right.
				query := strings.TrimSpace(p.src[startPos:intoByteStart] + strings.Repeat(" ", targetsEndByte-intoByteStart) + p.src[targetsEndByte:endPos])
				p.queries = append(p.queries, Query{Text: query, Pos: startPos})
				return &SelectIntoStmt{pos: startPos, SQL: query, Targets: targets, Strict: strict, DML: isDML}, nil
			}
			sql := strings.TrimSpace(p.src[startPos:endPos])
			p.queries = append(p.queries, Query{Text: sql, Pos: startPos})
			return &SQLStmt{pos: startPos, SQL: sql}, nil
		}
		prev = t
		p.advance()
	}
	return nil, p.yyerror(p.cur(), "unexpected end of function definition")
}

// createsRoutine reports CREATE [OR REPLACE] {FUNCTION | PROCEDURE}.
func (p *bodyParser) createsRoutine() bool {
	at := func(i int, word string) bool { return p.idx+i < len(p.tokens) && isWord(p.tokens[p.idx+i], word) }
	i := 1
	if at(1, "or") && at(2, "replace") {
		i = 3
	}
	return at(0, "create") && (at(i, "function") || at(i, "procedure"))
}

// parseExecute parses stmt_dynexecute: INTO and USING come in either order.
func (p *bodyParser) parseExecute() (*ExecuteStmt, error) {
	stmt := &ExecuteStmt{pos: p.advance().Pos}
	ends := func(t parser.Token) bool {
		return t.Kind == parser.TokenSymbol && t.Value == ";" ||
			t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwInto || t.Keyword == parser.KwUsing)
	}
	var err error
	if stmt.Query, err = p.scanExprTo("INTO or USING or ;", ends); err != nil {
		return nil, err
	}
	for {
		switch t := p.cur(); {
		case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwInto && stmt.Into == nil:
			p.advance()
			if stmt.Into, stmt.Strict, err = p.intoTargets(); err != nil {
				return nil, err
			}
			if stmt.Into == nil {
				return nil, p.unexpected()
			}
		case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwUsing && stmt.Using == nil:
			if stmt.Using, err = p.usingArgs(", or ; or INTO", ends); err != nil {
				return nil, err
			}
		case t.Kind == parser.TokenSymbol && t.Value == ";":
			p.advance()
			return stmt, nil
		default:
			return nil, p.unexpected()
		}
	}
}

// usingArgs reads `USING expr, ...` up to a token that ends.
func (p *bodyParser) usingArgs(expected string, ends func(parser.Token) bool) (args []parser.Expr, err error) {
	comma := func(t parser.Token) bool { return t.Kind == parser.TokenSymbol && t.Value == "," }
	for {
		p.advance() // USING or the comma
		arg, err := p.scanExprTo(expected, func(t parser.Token) bool { return comma(t) || ends(t) })
		if err != nil {
			return nil, err
		}
		if args = append(args, arg); !comma(p.cur()) {
			return args, nil
		}
	}
}

// parseRaise parses a RAISE statement (pl_gram.y stmt_raise):
//
//	RAISE ;                                          -- re-raise
//	RAISE [level] 'format' [, expr ...] [USING ...] ;
//	RAISE [level] condition_name [USING ...] ;
//	RAISE [level] SQLSTATE 'xxxxx' [USING ...] ;
//	RAISE [level] USING option = expr [, ...] ;
//
// Level defaults to EXCEPTION. M0096-0012, M0149-0001h1a2.
func (p *bodyParser) parseRaise() (*RaiseStmt, error) {
	st := &RaiseStmt{pos: p.cur().Pos, Level: "exception"}
	p.advance() // RAISE
	isSym := func(t parser.Token, v string) bool { return t.Kind == parser.TokenSymbol && t.Value == v }
	isUsing := func(t parser.Token) bool { return isLabel(t) && strings.EqualFold(t.Value, "using") }
	if isSym(p.cur(), ";") {
		p.advance()
		st.ReRaise = true
		return st, nil
	}
	if t := p.cur(); isLabel(t) {
		switch val := strings.ToLower(t.Value); val {
		case "exception", "warning", "notice", "info", "log", "debug":
			st.Level = val
			p.advance()
		}
	}
	switch t := p.cur(); {
	case t.Kind == parser.TokenStringLit:
		st.HasFormat, st.Format = true, t.Value
		p.advance()
		if t = p.cur(); !isSym(t, ",") && !isSym(t, ";") && !isUsing(t) {
			return nil, p.yyerror(t, "syntax error")
		}
		for isSym(p.cur(), ",") {
			p.advance()
			param, err := p.scanExprTo(", or ; or USING", func(t parser.Token) bool {
				return isSym(t, ",") || isSym(t, ";") || isUsing(t)
			})
			if err != nil {
				return nil, err
			}
			st.Params = append(st.Params, param)
		}
	case isUsing(t):
	case !isLabel(t):
		return nil, p.yyerror(t, "syntax error")
	default:
		p.advance()
		if strings.EqualFold(t.Value, "sqlstate") {
			lit := p.cur()
			if lit.Kind != parser.TokenStringLit {
				return nil, p.yyerror(lit, "syntax error")
			}
			if len(lit.Value) != 5 || strings.Trim(lit.Value, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
				return nil, p.yyerror(lit, "invalid SQLSTATE code")
			}
			st.SQLState = lit.Value
			p.advance()
		} else {
			st.ConditionName = t.Value
			if len(errcodes.PLpgSQLConditionCodes(t.Value)) == 0 {
				return nil, &SyntaxError{Pos: t.Pos, NoPos: true, Code: "42704",
					Message: fmt.Sprintf("unrecognized exception condition \"%s\"", t.Value)}
			}
		}
		if t = p.cur(); !isSym(t, ";") && !isUsing(t) {
			return nil, p.yyerror(t, "syntax error")
		}
	}
	if isUsing(p.cur()) {
		for more := true; more; more = isSym(p.cur(), ",") {
			p.advance()
			t := p.cur()
			opt := RaiseOption{Name: strings.ToUpper(t.Value)}
			if !isLabel(t) || !raiseOptionNames[opt.Name] {
				return nil, p.yyerror(t, "unrecognized RAISE statement option")
			}
			p.advance()
			if t = p.cur(); t.Value != "=" && t.Value != ":=" {
				return nil, p.yyerror(t, `syntax error, expected "="`)
			}
			p.advance()
			var err error
			opt.Expr, err = p.scanExprTo(", or ;", func(t parser.Token) bool { return isSym(t, ",") || isSym(t, ";") })
			if err != nil {
				return nil, err
			}
			st.Options = append(st.Options, opt)
		}
	}
	p.advance() // ;
	if st.HasFormat {
		n := strings.Count(strings.ReplaceAll(st.Format, "%%", ""), "%")
		p.latest = st.pos
		if n < len(st.Params) {
			return nil, &SyntaxError{Pos: st.pos, Code: "42601", NoPos: true, Message: "too many parameters specified for RAISE"}
		}
		if n > len(st.Params) {
			return nil, &SyntaxError{Pos: st.pos, Code: "42601", NoPos: true, Message: "too few parameters specified for RAISE"}
		}
	}
	return st, nil
}

// raiseOptionNames is pl_gram.y's option_value keyword set.
var raiseOptionNames = map[string]bool{
	"MESSAGE": true, "DETAIL": true, "HINT": true, "ERRCODE": true, "COLUMN": true,
	"CONSTRAINT": true, "DATATYPE": true, "TABLE": true, "SCHEMA": true,
}

// typeOf reads `name%TYPE` or `name%ROWTYPE`, if that is what follows.
func (p *bodyParser) typeOf() (names []string, row bool) {
	n := 0
	if t := p.cur(); t.Kind == parser.TokenParam {
		names, n = []string{"$" + strings.TrimPrefix(t.Value, "$")}, 1
	}
	for ; n%2 == 0 && isLabel(p.peek(n)); n += 2 {
		names = append(names, p.peek(n).Value)
		if t := p.peek(n + 1); t.Kind != parser.TokenSymbol || t.Value != "." {
			n++
			break
		}
	}
	if t := p.peek(n); t.Kind != parser.TokenOperator || t.Value != "%" {
		return nil, false
	}
	row = isWord(p.peek(n+1), "rowtype")
	if !row && !isWord(p.peek(n+1), "type") {
		return nil, false
	}
	p.idx += n + 2
	return names, row
}

// arrayDecoration reads `[ARRAY] [[n]]...`.
func (p *bodyParser) arrayDecoration() (isArray bool) {
	symbol := func(v string) bool { return p.cur().Kind == parser.TokenSymbol && p.cur().Value == v }
	if isWord(p.cur(), "array") {
		p.advance()
		isArray = true
	}
	for symbol("[") {
		isArray = true
		if p.advance(); !symbol("]") {
			p.advance()
		}
		p.acceptSymbol("]")
	}
	return isArray
}

// parseTypeRef is the last part of read_datatype: it takes what stands before something that
// can follow a type in a declaration and lets the SQL parser read it as a column's type.
func (p *bodyParser) parseTypeRef() (parser.ColumnType, error) {
	fail := func(err error) (parser.ColumnType, error) { return parser.ColumnType{}, err }
	first := p.cur()
	for depth := 0; !isSemicolon(p.cur()); p.advance() {
		t := p.cur()
		if t.Kind == parser.TokenEOF {
			if depth != 0 {
				return fail(p.yyerror(t, "mismatched parentheses"))
			}
			return fail(p.yyerror(t, "incomplete data type declaration"))
		}
		if isWord(t, "collate") && !p.isQuoted(t) || t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwNot || t.Keyword == parser.KwDefault) {
			break
		}
		if t.Kind != parser.TokenSymbol && t.Kind != parser.TokenOperator {
			continue
		}
		if t.Value == "=" || t.Value == ":=" || depth == 0 && (t.Value == "," || t.Value == ")") {
			break
		}
		switch t.Value {
		case "(":
			depth++
		case ")":
			depth--
		}
	}
	src := strings.TrimSpace(p.src[first.Pos:p.cur().Pos])
	if src == "" {
		return fail(p.yyerror(p.cur(), "missing data type declaration"))
	}
	if strings.EqualFold(src, "trigger") { // the grammar has it only as a result
		return parser.ColumnType{Name: "trigger"}, nil
	}
	const prefix = "CREATE TABLE _t (_c "
	stmts, err := parser.Parse(prefix + src + ")")
	if err != nil {
		err = p.exprError(first.Pos-len(prefix), len(prefix)+len(src), err)
		if se, ok := err.(*SyntaxError); ok {
			if se.Pos >= first.Pos+len(src) {
				se.Pos, se.Message = first.Pos+len(src), "syntax error at end of input"
			}
			se.Context = fmt.Sprintf("invalid type name \"%s\"", src)
		}
		return fail(err)
	}
	if len(stmts) == 1 {
		if ct, ok := stmts[0].(*parser.CreateTableStmt); ok && len(ct.Columns) == 1 {
			return ct.Columns[0].Type, nil
		}
	}
	return fail(p.yyerror(first, "syntax error"))
}

// parsePLExpr parses a PL/pgSQL expression. PL/pgSQL evaluates every
// expression as the query `SELECT <expr>` (pl_exec.c exec_eval_expr; the
// expression is any text that completes a SELECT target list), so
// `setting::int FROM pg_settings WHERE name = 'block_size'` is a valid
// initializer or IF condition. A source that is not a plain expression is
// therefore read as the scalar subquery `(SELECT <expr>)`: one row gives its
// value, zero rows NULL. M0149-0017 (026_overwrite_contrecord's DO block).
//
// moved is what this adds to the positions.
func parsePLExpr(src string) (_ parser.Expr, moved int, _ error) {
	expr, err := parser.ParseExpr(src)
	if err == nil {
		return expr, 0, nil
	}
	const prefix = "(SELECT "
	if sub, serr := parser.ParseExpr(prefix + src + ")"); serr == nil {
		return sub, len(prefix), nil
	}
	return nil, 0, err
}

// assigned marks value, which ends here, as the value of the assignment that starts at start.
func (p *bodyParser) assigned(start int, value parser.Expr) {
	src := p.sources[value]
	text := strings.TrimSpace(p.src[start:p.cur().Pos])
	src.Offset += len(text) - len(src.Text)
	src.Text, src.Assign = text, true
	p.sources[value] = src
}

// parseReturn parses `RETURN [NEXT] expr;`. RETURN NEXT emits one row
// from a SETOF function and continues; plain RETURN exits the function.
// parseReturn parses `RETURN [NEXT] expr;` or `RETURN QUERY <select>;`.
// RETURN NEXT emits one row from a SETOF function and continues; plain RETURN
// exits the function; RETURN QUERY runs a SELECT and returns all rows.
func (p *bodyParser) parseReturn() (Stmt, error) {
	retTok, err := p.expectKeyword(parser.KwReturn)
	if err != nil {
		return nil, err
	}
	// Bare `RETURN;` (no expression) — valid for functions returning VOID, and
	// the canonical way to exit a procedure / void function early. PostgreSQL
	// treats the result as NULL. M0118-0009 (subxid-overflow gen_subxids).
	if p.cur().Kind == parser.TokenEOF {
		return nil, p.yyerror(p.cur(), "unexpected end of function definition")
	}
	ret := Return{Pos: retTok.Pos, ValuePos: p.cur().Pos}
	if p.acceptSymbol(";") {
		p.returns = append(p.returns, ret)
		return &ReturnStmt{pos: retTok.Pos, Expr: nil}, nil
	}
	// RETURN NEXT expr; — PL/pgSQL SETOF row emitter. M0097-0073.
	if p.cur().Kind == parser.TokenIdent && strings.EqualFold(p.cur().Value, "next") {
		p.advance() // consume NEXT
		p.returns = append(p.returns, Return{Kind: "NEXT", Pos: ret.Pos, ValuePos: p.cur().Pos, HasValue: p.cur().Value != ";"})
		// RETURN NEXT; with no expression — emits current OUT param values as a row.
		if p.acceptSymbol(";") {
			return &ReturnNextStmt{pos: retTok.Pos, Expr: nil}, nil
		}
		expr, err := p.scanExprToSemicolon()
		if err != nil {
			return nil, err
		}
		if !p.acceptSymbol(";") {
			return nil, p.unexpected()
		}
		return &ReturnNextStmt{pos: retTok.Pos, Expr: expr}, nil
	}
	// RETURN QUERY <select>; — runs a query and returns all rows. M0097-0024.
	if p.cur().Kind == parser.TokenIdent && strings.EqualFold(p.cur().Value, "query") {
		p.advance() // consume QUERY
		p.returns = append(p.returns, Return{Kind: "QUERY", Pos: ret.Pos})
		if t := p.cur(); t.Kind == parser.TokenKeyword && t.Keyword == parser.KwExecute {
			dyn, err := p.parseExecute()
			if err != nil {
				return nil, err
			}
			if dyn.Into != nil {
				return nil, &SyntaxError{Pos: t.Pos, Code: "42601", Message: "syntax error at or near \"INTO\""}
			}
			return &ReturnQueryStmt{pos: retTok.Pos, Dynamic: dyn}, nil
		}
		start, querySrc, err := p.scanSQL(";", false, isSemicolon)
		if err != nil {
			return nil, err
		}
		p.advance() // ;
		p.queries = append(p.queries, Query{Text: querySrc, Pos: start})
		return &ReturnQueryStmt{pos: retTok.Pos, QuerySrc: querySrc}, nil
	}
	ret.HasValue = true
	p.returns = append(p.returns, ret)
	expr, err := p.scanExprToSemicolon()
	if err != nil {
		return nil, err
	}
	if !p.acceptSymbol(";") {
		return nil, p.unexpected()
	}
	return &ReturnStmt{pos: retTok.Pos, Expr: expr}, nil
}
