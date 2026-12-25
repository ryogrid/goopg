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
func Parse(src string) (*Block, error) {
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
			return nil, &SyntaxError{Pos: le.Pos, Message: le.Message}
		}
		return nil, &SyntaxError{Pos: 0, Message: err.Error()}
	}
	for i := range toks { // isPLVarNameToken knows them by their source
		if toks[i].Kind == parser.TokenQuotedIdent {
			toks[i].Kind = parser.TokenIdent
		}
	}
	p := &bodyParser{src: src, tokens: toks}
	b, err := p.parseTopBlock()
	if err != nil {
		if se, ok := err.(*SyntaxError); ok {
			se.Near = p.latest
		}
		return nil, err
	}
	b.VariableConflict, b.Declared, b.Sources, b.Returns = conflict, p.declared, p.sources, p.returns
	b.Queries, b.Unknown = p.queries, p.unknown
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
	// scopes are the variables of the blocks and loops around the current token.
	scopes   []map[string]*Declaration
	declared []*Declaration
	sources  map[parser.Expr]Source
	returns  []Return
	queries  []Query
	unknown  []Target
	// latest is the position of the last declaration or completed statement
	// (plpgsql_latest_lineno).
	latest int
	loops  int // around the current token
}

// enter opens a scope with the variables of decls, until leave is called.
func (p *bodyParser) enter(decls []*Declaration) (leave func()) {
	scope := map[string]*Declaration{}
	for _, d := range decls {
		scope[d.Name] = d
	}
	p.scopes = append(p.scopes, scope)
	return func() { p.scopes = p.scopes[:len(p.scopes)-1] }
}

// checkAssignable is check_assignable of pl_gram.y for targets, of which each may
// have a field.
func (p *bodyParser) checkAssignable(pos int, targets ...string) error {
	for _, t := range targets {
		name, _, field := strings.Cut(t, ".")
		known := field // it may be the name of a block or of the function
		for _, scope := range slices.Backward(p.scopes) {
			if d, ok := scope[name]; ok {
				known = true
				if d.Constant {
					return &SyntaxError{Pos: pos, Code: "22005", Message: fmt.Sprintf("variable \"%s\" is declared CONSTANT", name)}
				}
				break
			}
		}
		if !known {
			p.unknown = append(p.unknown, Target{Name: name, Pos: pos})
		}
	}
	return nil
}

// intoTargets reads `[STRICT] target, ...` after INTO.
func (p *bodyParser) intoTargets() (targets []string, strict bool, err error) {
	if st := p.cur(); st.Kind == parser.TokenIdent && strings.EqualFold(st.Value, "strict") {
		strict = true
		p.advance()
	}
	pos := p.cur().Pos
	targets = p.targetList()
	return targets, strict, p.checkAssignable(pos, targets...)
}

// targetList reads variables and fields of records, separated by commas.
func (p *bodyParser) targetList() (targets []string) {
	for p.isPLVarNameToken(p.cur()) {
		name := p.advance().Value
		for p.cur().Kind == parser.TokenSymbol && p.cur().Value == "." && isLabel(p.peek(1)) {
			p.advance()
			name += "." + p.advance().Value
		}
		targets = append(targets, name)
		if !p.acceptSymbol(",") {
			break
		}
	}
	return targets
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

func (p *bodyParser) errAtCur(format string, args ...interface{}) error {
	return p.errAt(p.cur().Pos, format, args...)
}

// isLabel tells whether t can name a field, as every keyword can.
func isLabel(t parser.Token) bool {
	return t.Kind == parser.TokenIdent || t.Kind == parser.TokenKeyword
}

func (p *bodyParser) syntaxErrorAt(t parser.Token) error {
	return &SyntaxError{Pos: t.Pos, Code: "42601", Message: fmt.Sprintf("syntax error at or near \"%s\"", t.Value)}
}

// yyerror is plpgsql_yyerror for the token t.
func (p *bodyParser) yyerror(t parser.Token, msg string) error {
	if t.Kind == parser.TokenEOF {
		return &SyntaxError{Pos: t.Pos, Code: "42601", Message: msg + " at end of input"}
	}
	text := t.Value
	if t.Kind == parser.TokenStringLit {
		text = "'" + strings.ReplaceAll(text, "'", "''") + "'"
	}
	return &SyntaxError{Pos: t.Pos, Code: "42601", Message: fmt.Sprintf("%s at or near \"%s\"", msg, text)}
}

// exprError is the error of the SQL parser for the expression that starts at pos.
func (p *bodyParser) exprError(pos int, src, ctx string, err error) error {
	se, ok := err.(*parser.SyntaxError)
	if !ok {
		return p.errAt(pos, "%s: %v", ctx, err)
	}
	code := se.Code
	if code == "" {
		code = "42601"
	}
	msg := se.Message
	if !se.Raw {
		msg = fmt.Sprintf("syntax error at or near \"%s\"", msg)
	}
	at := se.Pos
	if strings.HasSuffix(msg, "at end of input") {
		at = len(src)
	}
	return &SyntaxError{Pos: pos + at, Code: code, Message: msg}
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
	return parser.Token{}, p.errAtCur("expected keyword %q", string(kw))
}

func (p *bodyParser) acceptSymbol(sym string) bool {
	t := p.cur()
	if t.Kind == parser.TokenSymbol && t.Value == sym {
		p.advance()
		return true
	}
	return false
}

// parseTopBlock parses `[DECLARE decls] BEGIN ... END [;]`.
// Trailing semicolon after END is optional — upstream's surface
// accepts it, and PL/pgSQL function bodies frequently include it.
func (p *bodyParser) parseTopBlock() (*Block, error) {
	startPos := p.cur().Pos
	var decls []*Declaration
	if p.cur().Kind == parser.TokenKeyword && p.cur().Keyword == parser.KwDeclare {
		p.advance()
		var err error
		decls, err = p.parseDeclSection()
		if err != nil {
			return nil, err
		}
	}
	beginTok, err := p.expectKeyword(parser.KwBegin)
	if err != nil {
		return nil, p.errAtCur("expected BEGIN at start of PL/pgSQL body")
	}
	if len(decls) == 0 {
		startPos = beginTok.Pos
	}
	defer p.enter(decls)()
	block := &Block{pos: startPos, Declarations: decls}
	// parseStmtList terminates at END or at "exception" identifier.
	stmts, excBlock, err := p.parseStmtListWithException(parser.KwEnd)
	if err != nil {
		return nil, err
	}
	if excBlock != nil {
		// The statements preceding EXCEPTION are the protected body: wrap them in
		// the ExceptionBlock's TryBody so a runtime error in any of them is caught
		// by the WHEN handlers. (Previously they were appended as siblings, leaving
		// TryBody empty — so an error aborted the list before the handler could
		// run.) M0118-0009 (intra-grant-inplace perm 10, design 0118-0117).
		excBlock.TryBody = stmts
		block.Statements = []Stmt{excBlock}
	} else {
		block.Statements = stmts
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	// Optional trailing semicolon after END — both `END` and
	// `END;` are upstream-legal.
	p.acceptSymbol(";")
	if p.cur().Kind != parser.TokenEOF {
		return nil, p.errAtCur("unexpected tokens after END")
	}
	return block, nil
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
			return nil, nil, p.errAtCur("unexpected EOF (expected END)")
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
		// Collect condition names until THEN.
		var conditions []string
		for {
			ct := p.cur()
			if ct.Kind == parser.TokenKeyword && ct.Keyword == parser.KwThen {
				p.advance()
				break
			}
			if ct.Kind == parser.TokenEOF {
				break
			}
			if (ct.Kind == parser.TokenIdent || ct.Kind == parser.TokenKeyword) &&
				strings.EqualFold(ct.Value, "sqlstate") && p.peek(1).Kind == parser.TokenStringLit {
				// WHEN SQLSTATE 'xxxxx' (pl_gram.y proc_condition): five
				// characters from [0-9A-Z], else "invalid SQLSTATE code".
				code := p.peek(1).Value
				if len(code) != 5 || strings.Trim(code, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
					return nil, p.errAtCur("invalid SQLSTATE code")
				}
				conditions = append(conditions, SQLStateConditionPrefix+code)
				p.advance()
				p.advance()
				continue
			}
			if ct.Kind == parser.TokenIdent || ct.Kind == parser.TokenKeyword {
				if !strings.EqualFold(ct.Value, "or") {
					conditions = append(conditions, ct.Value)
				}
			}
			p.advance()
		}
		// Parse handler body until next WHEN or END.
		handlerStmts, _, err := p.parseStmtListWithException(parser.KwEnd, parser.KwWhen)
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

// parseStmtList parses zero-or-more statements terminated by one
// of the provided keywords. Does NOT consume the terminator.
func (p *bodyParser) parseStmtList(terminators ...parser.Keyword) ([]Stmt, error) {
	var stmts []Stmt
Loop:
	for {
		t := p.cur()
		if t.Kind == parser.TokenEOF {
			return nil, p.errAtCur("unexpected EOF (expected one of %v)", terminators)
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

func (p *bodyParser) parseLoopBody() ([]Stmt, error) {
	p.loops++
	defer func() { p.loops-- }()
	return p.parseStmtList(parser.KwEnd)
}

func (p *bodyParser) parseStmt() (Stmt, error) {
	t := p.cur()
	switch {
	case p.isQuoted(t):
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
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwIf:
		return p.parseIf()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop:
		return p.parseLoop()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwWhile:
		return p.parseWhile()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwFor:
		return p.parseFor()
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwBegin || t.Keyword == parser.KwDeclare):
		return p.parseNestedBlock()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwPerform:
		return p.parsePerform()
	// `NULL;` — the no-op placeholder statement (e.g. an empty EXCEPTION
	// handler body). M0118-0009.
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwNull:
		nullTok := p.cur()
		p.advance() // consume NULL
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate NULL statement")
		}
		return &NullStmt{pos: nullTok.Pos}, nil
	// COMMIT; / ROLLBACK; — PL/pgSQL transaction control (non-atomic context
	// only). M0118-0008 (plpgsql-toast).
	case t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwCommit || t.Keyword == parser.KwRollback):
		tok := p.cur()
		rollback := t.Keyword == parser.KwRollback
		p.advance() // consume COMMIT/ROLLBACK
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate transaction-control statement")
		}
		return &TxControlStmt{pos: tok.Pos, Rollback: rollback}, nil
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwExit:
		return p.parseExit()
	case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwContinue:
		return p.parseContinue()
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
		t.Keyword == parser.KwWith || t.Keyword == parser.KwTable ||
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
		return p.parseForeach()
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
	}
	return nil, p.errAtCur("unsupported PL/pgSQL statement")
}

// parseNestedBlock parses a nested `[DECLARE decls] BEGIN [stmts] [EXCEPTION ...] END ;`
// sub-block statement. Returns a *Block. M0097-0003.
func (p *bodyParser) parseNestedBlock() (*Block, error) {
	var decls []*Declaration
	if p.acceptKeyword(parser.KwDeclare) {
		var err error
		if decls, err = p.parseDeclSection(); err != nil {
			return nil, err
		}
	}
	beginTok, err := p.expectKeyword(parser.KwBegin)
	if err != nil {
		return nil, err
	}
	defer p.enter(decls)()
	stmts, excBlock, err := p.parseStmtListWithException(parser.KwEnd)
	if err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, p.errAtCur("expected END to close nested BEGIN block")
	}
	p.acceptSymbol(";")
	block := &Block{pos: beginTok.Pos, Declarations: decls, Statements: stmts}
	if excBlock != nil {
		// Wrap the preceding statements as the ExceptionBlock's protected body so
		// their errors are caught by the handlers (see parseTopBlock). M0118-0009.
		excBlock.TryBody = stmts
		block.Statements = []Stmt{excBlock}
	}
	return block, nil
}

// parseLoop parses `LOOP stmts END LOOP ;`.
func (p *bodyParser) parseLoop() (*LoopStmt, error) {
	loopTok, err := p.expectKeyword(parser.KwLoop)
	if err != nil {
		return nil, err
	}
	body, err := p.parseLoopBody()
	if err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwLoop); err != nil {
		return nil, p.errAtCur("expected END LOOP to close LOOP statement")
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate LOOP statement")
	}
	return &LoopStmt{pos: loopTok.Pos, Body: body}, nil
}

// parseWhile parses `WHILE cond LOOP stmts END LOOP ;`.
func (p *bodyParser) parseWhile() (*WhileStmt, error) {
	whileTok, err := p.expectKeyword(parser.KwWhile)
	if err != nil {
		return nil, err
	}
	cond, err := p.scanExprToKeyword("WHILE condition", parser.KwLoop)
	if err != nil {
		return nil, err
	}
	p.advance() // LOOP
	body, err := p.parseLoopBody()
	if err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwLoop); err != nil {
		return nil, p.errAtCur("expected END LOOP to close WHILE statement")
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate WHILE statement")
	}
	return &WhileStmt{pos: whileTok.Pos, Cond: cond, Body: body}, nil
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
func (p *bodyParser) parseFor() (Stmt, error) {
	forTok, err := p.expectKeyword(parser.KwFor)
	if err != nil {
		return nil, err
	}
	varPos := p.cur().Pos
	targets := p.targetList()
	if targets == nil {
		return nil, p.errAtCur("expected loop variable name")
	}
	if _, err := p.expectKeyword(parser.KwIn); err != nil {
		return nil, err
	}
	isReverse := p.acceptKeyword(parser.KwReverse)

	// As in for_control of pl_gram.y: whatever has no `..` before LOOP is a query.
	execute := p.cur().Kind == parser.TokenKeyword && p.cur().Keyword == parser.KwExecute
	if execute || !p.dotDotBeforeLoop() {
		if isReverse && !execute {
			return nil, &SyntaxError{Pos: varPos, Code: "42601", Message: "cannot specify REVERSE in query FOR loop"}
		}
		n := len(p.unknown)
		if err := p.checkAssignable(varPos, targets...); err != nil {
			return nil, err
		}
		if len(targets) == 1 && len(p.unknown) > n {
			p.unknown[n].Loop = true
		}
		loop := &ForSelectStmt{pos: forTok.Pos, Targets: targets}
		atLoop := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwLoop }
		if execute {
			loop.Execute = &ExecuteStmt{pos: p.advance().Pos}
			using := func(t parser.Token) bool { return t.Kind == parser.TokenKeyword && t.Keyword == parser.KwUsing }
			if loop.Execute.Query, err = p.scanExprTo("EXECUTE query", func(t parser.Token) bool { return atLoop(t) || using(t) }); err != nil {
				return nil, err
			}
			if using(p.cur()) {
				if loop.Execute.Using, err = p.usingArgs(atLoop); err != nil {
					return nil, err
				}
			}
		} else {
			start, depth := p.cur().Pos, 0
			for ; p.cur().Kind != parser.TokenEOF; p.advance() {
				t := p.cur()
				if t.Kind == parser.TokenSymbol && t.Value == "(" {
					depth++
				} else if t.Kind == parser.TokenSymbol && t.Value == ")" {
					depth--
				} else if depth == 0 && atLoop(t) {
					break
				}
			}
			loop.SQL = strings.TrimSpace(p.src[start:p.cur().Pos])
			p.queries = append(p.queries, Query{Text: loop.SQL, Pos: start})
		}
		if _, err := p.expectKeyword(parser.KwLoop); err != nil {
			return nil, err
		}
		if loop.Body, err = p.parseLoopBody(); err != nil {
			return nil, err
		}
		if _, err := p.expectKeyword(parser.KwEnd); err != nil {
			return nil, err
		}
		if _, err := p.expectKeyword(parser.KwLoop); err != nil {
			return nil, p.errAtCur("expected END LOOP to close FOR statement")
		}
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate FOR statement")
		}
		return loop, nil
	}
	if len(targets) > 1 {
		return nil, &SyntaxError{Pos: varPos, Code: "42601", Message: "integer FOR loop must have only one target variable"}
	}

	// Integer-range FOR: FOR var IN [REVERSE] lower..upper [BY step] LOOP.
	lower, err := p.scanExprTo("lower bound", func(t parser.Token) bool {
		return t.Kind == parser.TokenOperator && t.Value == ".."
	})
	if err != nil {
		return nil, err
	}
	p.advance() // ..
	upper, err := p.scanExprTo("upper bound", func(t parser.Token) bool {
		return t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwLoop || t.Keyword == parser.KwBy)
	})
	if err != nil {
		return nil, err
	}
	var step parser.Expr
	if p.acceptKeyword(parser.KwBy) {
		step, err = p.scanExprToKeyword("BY step", parser.KwLoop)
		if err != nil {
			return nil, err
		}
	}
	p.advance() // LOOP
	// The loop has a variable of its own.
	defer p.enter([]*Declaration{{Name: targets[0], Type: parser.ColumnType{Name: "int4"}}})()
	body, err := p.parseLoopBody()
	if err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwEnd); err != nil {
		return nil, err
	}
	if _, err := p.expectKeyword(parser.KwLoop); err != nil {
		return nil, p.errAtCur("expected END LOOP to close FOR statement")
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate FOR statement")
	}
	return &ForStmt{
		pos:     forTok.Pos,
		Var:     targets[0],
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
	srcStart := p.cur().Pos
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == ";" {
		return nil, p.errAt(srcStart, "PERFORM expression requires a non-empty expression")
	}
	for p.cur().Kind != parser.TokenEOF {
		if p.cur().Kind == parser.TokenSymbol && p.cur().Value == ";" {
			break
		}
		p.advance()
	}
	if p.cur().Kind != parser.TokenSymbol || p.cur().Value != ";" {
		return nil, p.errAtCur("expected ';' to terminate PERFORM statement")
	}
	raw := strings.TrimSpace(p.src[srcStart:p.cur().Pos])
	p.advance() // consume ';'
	if raw == "" {
		return nil, p.errAt(srcStart, "PERFORM expression requires a non-empty expression")
	}
	p.queries = append(p.queries, Query{Text: raw, Pos: srcStart, Select: true})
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
		return nil, p.errAtCur("syntax error at or near %q", t.Value)
	}
	p.advance() // consume DIAGNOSTICS
	for {
		target := p.cur()
		if target.Kind != parser.TokenIdent && target.Kind != parser.TokenKeyword {
			return nil, p.errAtCur("syntax error at or near %q", target.Value)
		}
		p.advance()
		if op := p.cur(); !assigns(op) || op.Value == "[" {
			return nil, p.errAtCur("syntax error at or near %q", op.Value)
		}
		p.advance()
		itemTok := p.cur()
		item := strings.ToUpper(itemTok.Value)
		stackedOnly, known := getDiagItems[item]
		if item != "PG_CONTEXT" {
			if !known || (itemTok.Kind != parser.TokenIdent && itemTok.Kind != parser.TokenKeyword) {
				return nil, p.errAtCur("unrecognized GET DIAGNOSTICS item")
			}
			if stackedOnly && !stmt.Stacked {
				return nil, p.errAt(getTok.Pos, "diagnostics item %s is not allowed in GET CURRENT DIAGNOSTICS", item)
			}
			if !stackedOnly && stmt.Stacked {
				return nil, p.errAt(getTok.Pos, "diagnostics item %s is not allowed in GET STACKED DIAGNOSTICS", item)
			}
		}
		p.advance()
		if err := p.checkAssignable(target.Pos, target.Value); err != nil {
			return nil, err
		}
		stmt.Items = append(stmt.Items, GetDiagItem{Target: target.Value, Item: item})
		if p.acceptSymbol(",") {
			continue
		}
		break
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("syntax error at or near %q", p.cur().Value)
	}
	return stmt, nil
}

// parseExit parses `EXIT [ WHEN cond ] ;`.
func (p *bodyParser) parseExit() (*ExitStmt, error) {
	exitTok, err := p.expectKeyword(parser.KwExit)
	if err != nil {
		return nil, err
	}
	e := &ExitStmt{pos: exitTok.Pos}
	if p.acceptKeyword(parser.KwWhen) {
		cond, err := p.scanExprToSemicolon("EXIT WHEN condition")
		if err != nil {
			return nil, err
		}
		e.Cond = cond
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate EXIT statement")
	}
	if p.loops == 0 {
		return nil, &SyntaxError{Pos: e.pos, Code: "42601", Message: "EXIT cannot be used outside a loop, unless it has a label"}
	}
	return e, nil
}

// parseContinue parses `CONTINUE [ WHEN cond ] ;`.
func (p *bodyParser) parseContinue() (*ContinueStmt, error) {
	contTok, err := p.expectKeyword(parser.KwContinue)
	if err != nil {
		return nil, err
	}
	c := &ContinueStmt{pos: contTok.Pos}
	if p.acceptKeyword(parser.KwWhen) {
		cond, err := p.scanExprToSemicolon("CONTINUE WHEN condition")
		if err != nil {
			return nil, err
		}
		c.Cond = cond
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate CONTINUE statement")
	}
	if p.loops == 0 {
		return nil, &SyntaxError{Pos: c.pos, Code: "42601", Message: "CONTINUE cannot be used outside a loop"}
	}
	return c, nil
}

// parseIf parses `IF cond THEN stmts [ ELSIF cond THEN stmts ]* [ ELSE stmts ] END IF ;`.
func (p *bodyParser) parseIf() (*IfStmt, error) {
	ifTok, err := p.expectKeyword(parser.KwIf)
	if err != nil {
		return nil, err
	}
	cond, err := p.scanExprToKeyword("IF condition", parser.KwThen)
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
		elsifCond, err := p.scanExprToKeyword("ELSIF condition", parser.KwThen)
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
		return nil, p.errAtCur("expected END IF to close IF statement")
	}
	if _, err := p.expectKeyword(parser.KwIf); err != nil {
		return nil, p.errAtCur("expected END IF (missing IF keyword)")
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate IF statement")
	}
	return ifStmt, nil
}

// scanExprToKeyword scans tokens up to (but not including) the
// provided terminator keyword, slices the original source, and
// feeds it through `parser.ParseExpr`.
func (p *bodyParser) scanExprToKeyword(ctx string, term parser.Keyword) (parser.Expr, error) {
	return p.scanExprTo(ctx, func(t parser.Token) bool {
		return t.Kind == parser.TokenKeyword && t.Keyword == term
	})
}

// scanExprTo scans tokens until the predicate matches, slices the
// original source, and feeds it through `parser.ParseExpr`.
func (p *bodyParser) scanExprTo(ctx string, stop func(parser.Token) bool) (parser.Expr, error) {
	exprStart := p.cur().Pos
	depth := 0
	for t := p.cur(); t.Kind != parser.TokenEOF; t = p.cur() {
		if depth <= 0 && stop(t) {
			break
		}
		if t.Kind == parser.TokenSymbol || t.Kind == parser.TokenOperator {
			switch t.Value {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			}
		}
		p.advance()
	}
	exprEnd := p.cur().Pos
	if !stop(p.cur()) {
		return nil, p.errAtCur("unexpected end of %s", ctx)
	}
	exprSrc := strings.TrimSpace(p.src[exprStart:exprEnd])
	if exprSrc == "" {
		return nil, p.errAt(exprStart, "%s requires a non-empty expression", ctx)
	}
	expr, moved, err := parsePLExpr(exprSrc)
	if err != nil {
		return nil, p.exprError(exprStart, exprSrc, ctx, err)
	}
	if p.sources == nil {
		p.sources = map[parser.Expr]Source{}
	}
	p.sources[expr] = Source{Text: exprSrc, Offset: -moved, Query: moved > 0}
	return expr, nil
}

// parseDeclSection parses one-or-more declarations terminated by
// the `BEGIN` keyword. Empty DECLARE sections (the bare `DECLARE
// BEGIN END` form) are upstream-legal but useless; we accept them
// since the alternative is a special-case lookahead the future
// label-prefix parser would have to undo anyway.
func (p *bodyParser) parseDeclSection() ([]*Declaration, error) {
	var decls []*Declaration
	for {
		if p.cur().Kind == parser.TokenKeyword && p.cur().Keyword == parser.KwBegin {
			return decls, nil
		}
		if p.cur().Kind == parser.TokenEOF {
			return nil, p.errAtCur("expected BEGIN after DECLARE section")
		}
		name := p.cur()
		if slices.ContainsFunc(decls, func(d *Declaration) bool { return d.Name == name.Value }) {
			return nil, p.yyerror(name, "duplicate declaration")
		}
		d, err := p.parseDeclaration(decls)
		if err != nil {
			return nil, err
		}
		decls = append(decls, d)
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
// before are the declarations before it in the same section.
func (p *bodyParser) parseDeclaration(before []*Declaration) (*Declaration, error) {
	if !p.isPLVarNameToken(p.cur()) {
		return nil, p.errAtCur("expected variable name in DECLARE section")
	}
	nameTok := p.advance()
	d := &Declaration{pos: nameTok.Pos, Name: nameTok.Value}
	p.latest = d.pos
	if isWord(p.cur(), "constant") && !p.isQuoted(p.cur()) {
		p.advance()
		d.Constant = true
	}
	d.typePos = p.cur().Pos
	var err error
	if d.TypeOf, d.IsRow = p.typeOf(); d.TypeOf != nil {
		isArray := p.arrayDecoration()
		if v := p.variable(before, d.TypeOf); v != nil && !d.IsRow {
			d.Type, d.TypeOf, d.IsRow = v.Type, v.TypeOf, v.IsRow
		}
		d.Type.IsArray = d.Type.IsArray || isArray
	} else if d.Type, err = p.parseTypeRef(); err != nil {
		return nil, err
	}
	p.declared = append(p.declared, d)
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
		if d.Default, err = p.scanExprToSemicolon("declaration initializer"); err != nil {
			return nil, err
		}
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate declaration")
	}
	if d.NotNull && d.Default == nil {
		return nil, &SyntaxError{Pos: notNullPos, Code: "22004",
			Message: fmt.Sprintf("variable \"%s\" must have a default value, since it's declared NOT NULL", d.Name)}
	}
	return d, nil
}

// parseAssign parses `target := value;` or `target = value;`.
// Also handles `ident.field = expr;` — for `NEW.field` this is a real
// assignment to the trigger's new-row column (BEFORE triggers in PG can
// rewrite NEW.*); for `OLD.field` it is a no-op (OLD is immutable).
// M0096-0012; NEW-write path added M0100-0005p.
func (p *bodyParser) parseAssign() (Stmt, error) {
	nameTok := p.advance()
	// Handle dotted target: `ident.field ...`.
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "." {
		return p.parseDottedExprStmt(nameTok)
	}
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "[" {
		return p.parsePartAssign(nameTok, p.cur().Pos)
	}
	isAssign := false
	if p.cur().Kind == parser.TokenOperator && p.cur().Value == ":=" {
		isAssign = true
	} else if t := p.cur(); assigns(t) && t.Value == "=" {
		// The lexer emits '=' as TokenOperator; accept both to be safe.
		isAssign = true
	}
	if !isAssign {
		return nil, p.errAtCur("expected ':=' or '=' after %q", nameTok.Value)
	}
	p.advance() // := or =
	expr, err := p.scanExprToSemicolon("assignment value")
	if err != nil {
		return nil, err
	}
	p.assigned(nameTok.Pos, expr)
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate assignment")
	}
	return &AssignStmt{pos: nameTok.Pos, Target: nameTok.Value, Value: expr}, p.checkAssignable(nameTok.Pos, nameTok.Value)
}

// parseDottedExprStmt parses `ident.field [= expr] ;`.
// For `NEW.field := expr` in trigger context this produces a real
// assignment that targets the injected `_new_<field>` frame variable
// (BEFORE triggers in PG can rewrite NEW.*). For `OLD.field = ...` and
// any other prefix it is a no-op (OLD is immutable; record types are not
// supported in v0). M0096-0012; NEW-write path added M0100-0005p.
func (p *bodyParser) parseDottedExprStmt(nameTok parser.Token) (Stmt, error) {
	pos, dot := nameTok.Pos, p.cur().Pos
	prefix := nameTok.Value
	// Consume the '.' then the field identifier.
	p.advance() // '.'
	if !isLabel(p.cur()) {
		return nil, p.syntaxErrorAt(p.cur())
	}
	field := p.advance().Value
	if err := p.checkAssignable(pos, prefix+"."+field); err != nil {
		return nil, err
	}
	if v := p.cur().Value; p.cur().Kind == parser.TokenSymbol && (v == "[" || v == ".") {
		return p.parsePartAssign(nameTok, dot)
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
		expr, err := p.scanExprToSemicolon("assignment value")
		if err != nil {
			return nil, err
		}
		p.assigned(pos, expr)
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate assignment")
		}
		return &AssignStmt{pos: pos, Target: "_" + prefix + "_" + field, Value: expr}, nil
	}
	// Composite type field assignment: varName.fieldName := expr
	// Emit as AssignStmt with target "varname\x00fieldname" so the runtime
	// can distinguish it from a plain variable assignment. M0097-composite.
	if isAssign && prefix != "new" && prefix != "old" {
		p.advance() // consume ':=' or '='
		expr, err := p.scanExprToSemicolon("assignment value")
		if err != nil {
			return nil, err
		}
		p.assigned(pos, expr)
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate assignment")
		}
		return &AssignStmt{pos: pos, Target: prefix + "\x00" + field, Value: expr}, nil
	}
	return nil, p.syntaxErrorAt(nameTok)
}

// parsePartAssign parses the rest of `x[1].f := value;`, in which the path to the part
// starts at the offset from.
func (p *bodyParser) parsePartAssign(nameTok parser.Token, from int) (Stmt, error) {
	depth, end := 0, from
	for ; ; p.advance() {
		t := p.cur()
		if t.Kind == parser.TokenEOF || t.Kind == parser.TokenSymbol && t.Value == ";" {
			return nil, p.errAtCur("expected ':=' or '=' in assignment")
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
	value, err := p.scanExprToSemicolon("assignment value")
	if err != nil {
		return nil, err
	}
	p.assigned(nameTok.Pos, value)
	end = p.cur().Pos
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate assignment")
	}
	target := nameTok.Value
	if err := p.checkAssignable(nameTok.Pos, target); err != nil {
		return nil, err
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
	for p.cur().Kind != parser.TokenEOF {
		t := p.cur()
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
			continue // re-enter loop without the trailing advance below
		} else if t.Kind == parser.TokenSymbol && t.Value == ";" && depth == 0 {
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
	return nil, p.errAtCur("unterminated embedded SQL statement")
}

// parseExecute parses stmt_dynexecute: INTO and USING come in either order.
func (p *bodyParser) parseExecute() (*ExecuteStmt, error) {
	stmt := &ExecuteStmt{pos: p.advance().Pos}
	ends := func(t parser.Token) bool {
		return t.Kind == parser.TokenSymbol && t.Value == ";" ||
			t.Kind == parser.TokenKeyword && (t.Keyword == parser.KwInto || t.Keyword == parser.KwUsing)
	}
	var err error
	if stmt.Query, err = p.scanExprTo("EXECUTE query", ends); err != nil {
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
				return nil, p.errAtCur("expected variable name after INTO")
			}
		case t.Kind == parser.TokenKeyword && t.Keyword == parser.KwUsing && stmt.Using == nil:
			if stmt.Using, err = p.usingArgs(ends); err != nil {
				return nil, err
			}
		case t.Kind == parser.TokenSymbol && t.Value == ";":
			p.advance()
			return stmt, nil
		default:
			return nil, p.syntaxErrorAt(t)
		}
	}
}

// usingArgs reads `USING expr, ...` up to a token that ends.
func (p *bodyParser) usingArgs(ends func(parser.Token) bool) (args []parser.Expr, err error) {
	comma := func(t parser.Token) bool { return t.Kind == parser.TokenSymbol && t.Value == "," }
	for {
		p.advance() // USING or the comma
		arg, err := p.scanExprTo("USING argument", func(t parser.Token) bool { return comma(t) || ends(t) })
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
			param, err := p.scanExprTo("RAISE parameter", func(t parser.Token) bool {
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
			opt.Expr, err = p.scanExprTo("RAISE option", func(t parser.Token) bool { return isSym(t, ",") || isSym(t, ";") })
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
	for ; isLabel(p.peek(n)); n += 2 {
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

// variable is the declaration of a variable around the current token or in decls, nil if
// name is none.
func (p *bodyParser) variable(decls []*Declaration, name []string) *Declaration {
	if len(name) != 1 {
		return nil
	}
	if i := slices.IndexFunc(decls, func(d *Declaration) bool { return d.Name == name[0] }); i >= 0 {
		return decls[i]
	}
	for _, scope := range slices.Backward(p.scopes) {
		if d := scope[name[0]]; d != nil {
			return d
		}
	}
	return nil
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

// parseTypeRef captures a SQL type spec — `name` or `schema.name`,
// optionally followed by `(N [, N ...])`. We re-use the SQL
// parser's type machinery by serialising the matched tokens into
// a string and feeding them through `parser.Parse("CREATE TABLE
// _ (_ <type>)")` — keeping a single source of truth for type
// parsing without exposing `parseColumnType` publicly.
func (p *bodyParser) parseTypeRef() (parser.ColumnType, error) {
	if p.cur().Kind != parser.TokenIdent {
		return parser.ColumnType{}, p.errAtCur("expected type name in declaration")
	}
	startPos := p.cur().Pos
	endPos := startPos
	consume := func() {
		t := p.advance()
		if endPos = t.Pos + len(t.Value); p.isQuoted(t) {
			endPos = t.Pos + len(strings.TrimRight(p.src[t.Pos:min(p.cur().Pos, len(p.src))], " \t\r\n"))
		}
	}
	consume() // first ident
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "." {
		consume()
		if p.cur().Kind != parser.TokenIdent {
			return parser.ColumnType{}, p.errAtCur("expected type name after '.'")
		}
		consume()
	}
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == "(" {
		// Walk to the matching ')' — type arg lists never nest in
		// Stage A. Capture verbatim source so the SQL type parser
		// reads the same bytes.
		depth := 1
		consume() // '('
		for depth > 0 {
			t := p.cur()
			if t.Kind == parser.TokenEOF {
				return parser.ColumnType{}, p.errAtCur("unterminated '(' in type spec")
			}
			if t.Kind == parser.TokenSymbol && t.Value == "(" {
				depth++
			} else if t.Kind == parser.TokenSymbol && t.Value == ")" {
				depth--
			}
			consume()
		}
	}
	// Save endPos before consuming array suffix — the SQL parser doesn't
	// support `text[]` notation, so we parse the base type only. M0097-0003.
	baseEndPos := endPos
	// Array suffix: text[] — consume '[]' pairs from token stream but exclude
	// from the source fed to the SQL type parser.
	isArray := p.arrayDecoration()
	src := p.src[startPos:baseEndPos]
	stmts, err := parser.Parse("CREATE TABLE _t (_c " + src + ")")
	if err != nil {
		return parser.ColumnType{}, p.errAt(startPos, "type %q: %v", src, err)
	}
	if len(stmts) != 1 {
		return parser.ColumnType{}, p.errAt(startPos, "type %q: expected 1 stmt", src)
	}
	ct, ok := stmts[0].(*parser.CreateTableStmt)
	if !ok || len(ct.Columns) != 1 {
		return parser.ColumnType{}, p.errAt(startPos, "type %q: parser produced unexpected shape", src)
	}
	typ := ct.Columns[0].Type
	// The suffix is excluded from the parsed source, so the array-ness is
	// recorded here. It was dropped, typing `a int[]` as int (M0146-0080).
	if isArray {
		typ.IsArray = true
	}
	return typ, nil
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

// scanExprToSemicolon scans tokens up to (but not including) the
// next top-level `;`, slices the original source over those
// bytes, and feeds the slice through `parser.ParseExpr` so the
// AST shape matches a SELECT target-list expression. Used by
// RETURN, assignment, and declaration initializers.
func (p *bodyParser) scanExprToSemicolon(ctx string) (parser.Expr, error) {
	exprStart := p.cur().Pos
	if p.cur().Kind == parser.TokenSymbol && p.cur().Value == ";" {
		return nil, p.errAt(exprStart, "%s requires a non-empty expression", ctx)
	}
	for p.cur().Kind != parser.TokenEOF {
		if p.cur().Kind == parser.TokenSymbol && p.cur().Value == ";" {
			break
		}
		p.advance()
	}
	exprEnd := p.cur().Pos
	if p.cur().Kind != parser.TokenSymbol || p.cur().Value != ";" {
		return nil, p.errAtCur("expected ';' to terminate %s", ctx)
	}
	exprSrc := strings.TrimSpace(p.src[exprStart:exprEnd])
	if exprSrc == "" {
		return nil, p.errAt(exprStart, "%s requires a non-empty expression", ctx)
	}
	expr, moved, err := parsePLExpr(exprSrc)
	if err != nil {
		return nil, p.exprError(exprStart, exprSrc, ctx, err)
	}
	if p.sources == nil {
		p.sources = map[parser.Expr]Source{}
	}
	p.sources[expr] = Source{Text: exprSrc, Offset: -moved, Query: moved > 0}
	return expr, nil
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
		expr, err := p.scanExprToSemicolon("RETURN NEXT expression")
		if err != nil {
			return nil, err
		}
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate RETURN NEXT")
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
				return nil, p.errAt(t.Pos, "RETURN QUERY EXECUTE has no INTO")
			}
			return &ReturnQueryStmt{pos: retTok.Pos, Dynamic: dyn}, nil
		}
		// Collect the raw SQL text up to the matching semicolon.
		sqlStart := p.cur().Pos
		for p.cur().Kind != parser.TokenEOF {
			if p.cur().Kind == parser.TokenSymbol && p.cur().Value == ";" {
				break
			}
			p.advance()
		}
		sqlEnd := p.cur().Pos
		if p.cur().Kind != parser.TokenSymbol || p.cur().Value != ";" {
			return nil, p.errAtCur("expected ';' to terminate RETURN QUERY")
		}
		querySrc := strings.TrimSpace(p.src[sqlStart:sqlEnd])
		if !p.acceptSymbol(";") {
			return nil, p.errAtCur("expected ';' to terminate RETURN QUERY")
		}
		p.queries = append(p.queries, Query{Text: querySrc, Pos: sqlStart})
		return &ReturnQueryStmt{pos: retTok.Pos, QuerySrc: querySrc}, nil
	}
	ret.HasValue = true
	p.returns = append(p.returns, ret)
	expr, err := p.scanExprToSemicolon("RETURN expression")
	if err != nil {
		return nil, err
	}
	if !p.acceptSymbol(";") {
		return nil, p.errAtCur("expected ';' to terminate RETURN")
	}
	return &ReturnStmt{pos: retTok.Pos, Expr: expr}, nil
}
