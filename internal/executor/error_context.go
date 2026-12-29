package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// errContextEntry is an entry of error_context_stack.
type errContextEntry struct {
	outer *errContextEntry
	errContexter
}

// errContexter tells what the server does. As an ErrorContextCallback, it can change ee
// instead of giving a line; for a notice ee is empty.
type errContexter interface {
	errContext(ctx *Context, ee *ExecError) string
}

// pushErrContext adds an entry to the stack of c, for as long as c lives or until the
// caller puts the old stack back.
func (c *Context) pushErrContext(e errContexter) (old *errContextEntry) {
	old = c.errContexts
	c.errContexts = &errContextEntry{outer: old, errContexter: e}
	return old
}

// inErrContext runs run with e on the stack.
func (c *Context) inErrContext(e errContexter, run func() error) error {
	old := c.pushErrContext(e)
	defer func() { c.errContexts = old }()
	return c.withErrContext(run())
}

// CalledFrom gives c, the context of a cursor, the error contexts of the statement that
// reads it, nil if there is none.
func (c *Context) CalledFrom(stmt *Context) {
	c.errContexts = nil
	if stmt != nil {
		c.errContexts = stmt.errContexts
		c.StatementNow = stmt.StatementNow
	}
}

// withErrContext gives err the CONTEXT of errfinish. The first call takes the whole stack,
// so it must come before the state that the entries report changes; later ones do nothing.
func (c *Context) withErrContext(err error) error {
	if err == nil || c.errContexts == nil {
		return err
	}
	var ee *ExecError
	if err = planErrorAsExec(err); !errors.As(err, &ee) || ee.contextDone {
		return err
	}
	out := *ee
	out.contextDone = true
	out.Context = c.errContextText(&out)
	return &out
}

// errContextText is ee's context followed by the lines of the stack.
func (c *Context) errContextText(ee *ExecError) string {
	if c.errContexts == nil {
		return ee.Context
	}
	var lines []string
	if ee.Context != "" {
		lines = append(lines, ee.Context)
	}
	for e := c.errContexts; e != nil; e = e.outer {
		if line := e.errContext(c, ee); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// noticeContext is the CONTEXT of a notice sent now.
func (c *Context) noticeContext(where string) string {
	return c.errContextText(&ExecError{Context: where})
}

// spiContext is _SPI_error_callback: a query, or an expression, of a function.
type spiContext struct {
	what, query string
	shift       int // of positions, to that in query
	values      []paramValue
}

func sqlStatementContext(query string) *spiContext {
	return &spiContext{what: "SQL statement", query: query}
}

func (s *spiContext) errContext(_ *Context, ee *ExecError) string {
	if ee.hasPosition() {
		pos := ee.Pos + s.shift
		for _, v := range s.values {
			if ee.Pos >= v.end {
				pos -= v.grown
			}
		}
		ee.InternalQuery, ee.InternalPos, ee.Pos, ee.AtStart = s.query, pos, 0, pos == 0
		return ""
	}
	return fmt.Sprintf("%s \"%s\"", s.what, s.query)
}

// syntaxError is the error for a query that cannot be parsed, with its position.
func syntaxError(err error) error {
	ee := *scriptExecError(err)
	var se *parser.SyntaxError
	ee.AtStart = errors.As(err, &se) && ee.Pos == 0
	return &ee
}

// sqlFunctionContext is sql_exec_error_callback. query counts from 1.
type sqlFunctionContext struct {
	routine *catalog.Routine
	query   int
}

func (s *sqlFunctionContext) errContext(_ *Context, ee *ExecError) string {
	if ee.hasPosition() {
		ee.InternalQuery, ee.InternalPos, ee.Pos = s.routine.Body, ee.Pos, 0
	}
	if s.query > 0 {
		return fmt.Sprintf("SQL function \"%s\" statement %d", s.routine.Name, s.query)
	}
	return fmt.Sprintf("SQL function \"%s\" during startup", s.routine.Name)
}

// plpgsqlErrState is what plpgsql_exec_error_callback reports.
type plpgsqlErrState struct {
	signature string
	stmt      plpgsql.Stmt
	declared  *plpgsql.Declaration
	text      string
}

const (
	errTextLocals = "during statement block local variable initialization"
	errTextReturn = "while casting return value to function's return type"
)

func (f *plpgsqlFrame) errContext(ctx *Context, ee *ExecError) string {
	ee.Pos = 0 // in the body, where PostgreSQL has none
	st := &f.errState
	if st.signature == "" {
		st.signature = "inline_code_block"
		if r := f.routine; r.OID != 0 {
			st.signature = RegOutSession(ctx, "regprocedure", r.OID)
		}
	}
	line := 0
	switch {
	case st.declared != nil:
		line = f.lineOf(st.declared.Pos())
	case st.stmt != nil:
		line = f.lineOf(st.stmt.Pos())
	}
	switch {
	case st.text != "" && line > 0:
		return fmt.Sprintf("PL/pgSQL function %s line %d %s", st.signature, line, st.text)
	case st.text != "":
		return fmt.Sprintf("PL/pgSQL function %s %s", st.signature, st.text)
	case line > 0:
		return fmt.Sprintf("PL/pgSQL function %s line %d at %s", st.signature, line, plpgsqlStmtTypename(st.stmt))
	}
	return "PL/pgSQL function " + st.signature
}

// lineOf is plpgsql_location_to_lineno.
func (f *plpgsqlFrame) lineOf(pos int) int {
	return bodyLine(f.routine.Body, pos)
}

func bodyLine(body string, pos int) int {
	return 1 + strings.Count(body[:min(max(pos, 0), len(body))], "\n")
}

// plpgsqlStmtTypename is plpgsql_stmt_typename.
func plpgsqlStmtTypename(stmt plpgsql.Stmt) string {
	switch s := stmt.(type) {
	case *plpgsql.Block, *plpgsql.ExceptionBlock:
		return "statement block"
	case *plpgsql.AssignStmt, *plpgsql.PartAssignStmt:
		return "assignment"
	case *plpgsql.IfStmt:
		return "IF"
	case *plpgsql.CaseStmt:
		return "CASE"
	case *plpgsql.AssertStmt:
		return "ASSERT"
	case *plpgsql.LoopStmt:
		return "LOOP"
	case *plpgsql.WhileStmt:
		return "WHILE"
	case *plpgsql.ForStmt:
		return "FOR with integer loop variable"
	case *plpgsql.ForSelectStmt:
		if s.Execute != nil {
			return "FOR over EXECUTE statement"
		}
		return "FOR over SELECT rows"
	case *plpgsql.ForCursorStmt:
		return "FOR over cursor"
	case *plpgsql.OpenStmt:
		return "OPEN"
	case *plpgsql.FetchStmt:
		if s.Move {
			return "MOVE"
		}
		return "FETCH"
	case *plpgsql.CloseStmt:
		return "CLOSE"
	case *plpgsql.ForeachStmt:
		return "FOREACH over array"
	case *plpgsql.ExitStmt:
		return "EXIT"
	case *plpgsql.ContinueStmt:
		return "CONTINUE"
	case *plpgsql.ReturnStmt:
		return "RETURN"
	case *plpgsql.ReturnNextStmt:
		return "RETURN NEXT"
	case *plpgsql.ReturnQueryStmt:
		return "RETURN QUERY"
	case *plpgsql.RaiseStmt:
		return "RAISE"
	case *plpgsql.SelectIntoStmt:
		return "SQL statement"
	case *plpgsql.SQLStmt:
		switch word, _, _ := strings.Cut(strings.ToUpper(s.SQL), " "); word {
		case "CALL", "DO":
			return word
		}
		return "SQL statement"
	case *plpgsql.ExecuteStmt:
		return "EXECUTE"
	case *plpgsql.GetDiagStmt:
		if s.Stacked {
			return "GET STACKED DIAGNOSTICS"
		}
		return "GET DIAGNOSTICS"
	case *plpgsql.PerformStmt:
		return "PERFORM"
	case *plpgsql.TxControlStmt:
		if s.Rollback {
			return "ROLLBACK"
		}
		return "COMMIT"
	}
	return "unknown"
}

// exprContext is the entry for the planning of the expression e, or nil.
func (f *plpgsqlFrame) exprContext(e parser.Expr) *spiContext {
	if f == nil {
		return nil
	}
	src, ok := f.sources[e]
	if !ok {
		return nil
	}
	what := "PL/pgSQL expression"
	if src.Assign {
		what = "PL/pgSQL assignment"
	}
	return &spiContext{what: what, query: src.Text, shift: src.Offset}
}

// planningError gives the error of the simple expression e the context of its text, if
// PostgreSQL finds it when it plans e: it has a position or comes from constants. pe is
// what was evaluated, nil if the error is older.
func (f *plpgsqlFrame) planningError(ctx *Context, e parser.Expr, pe optimizer.Expr, err error) error {
	var ee, found *ExecError
	if err = planErrorAsExec(err); !errors.As(err, &ee) || ee.contextDone {
		return ctx.withErrContext(err)
	}
	src := f.exprContext(e)
	failed := func(err error) error {
		if src == nil { // the caller has put it on the stack
			return ctx.withErrContext(err)
		}
		return ctx.inErrContext(src, func() error { return err })
	}
	// The hook for variables has no position.
	if strings.HasPrefix(ee.Message, "record \"") {
		out := *ee
		out.Pos = 0
		return failed(&out)
	}
	if strings.HasPrefix(ee.Message, "could not identify column ") { // the planner sees no row
		out := *ee
		out.AtStart = ee.Pos == 0
		return failed(&out)
	}
	// The interpreter does not check the types of operators and functions.
	if bound, berr := f.bindSelect(ctx, &parser.SelectStmt{Targets: []parser.ResTarget{{Expr: e}}}); berr == nil {
		_, perr := planForAnalysis(ctx, bound)
		if errors.As(planErrorAsExec(perr), &found) && (found.Pos > 0 || strings.HasPrefix(found.Code, "42")) {
			found.AtStart = found.Pos == 0
			return failed(found)
		}
	}
	switch {
	case ee.Pos > 0:
	case pe == nil:
		out := *ee
		out.AtStart, err = true, &out
	case src != nil:
		if _, ferr := optimizer.FoldConstantsIn(f.cat, pe); !errors.As(planErrorAsExec(ferr), &found) || found.Message != ee.Message {
			return ctx.withErrContext(err)
		}
	}
	return failed(err)
}

// stableInput reports whether the input function of t is not immutable.
func stableInput(ctx *Context, t catalog.Type) bool {
	switch name := strings.ToLower(t.Name); name {
	case "date", "time", "timetz", "timestamp", "timestamptz", "interval", "money":
		return true
	default:
		return t.IsArray || isRegIdentifierTypeName(name) || rangeColumnType(ctx, name) || catalog.TypeNameToOID(name) == catalog.OIDText && !isTextTypeName(name)
	}
}

// assignError is the error of the cast of e's value to the type typ of a variable:
// PostgreSQL makes that cast in the expression of an assignment, so it fails in planning
// for a constant if the functions of the cast are immutable.
func (f *plpgsqlFrame) assignError(ctx *Context, e parser.Expr, typ catalog.Type, err error) error {
	var ee *ExecError
	src := f.exprContext(e)
	if src == nil || src.what != "PL/pgSQL assignment" || !errors.As(err, &ee) || ee.contextDone ||
		ee.Code == "23514" || ee.Code == "23502" || // a domain is not checked in planning
		rowElements(e) != nil {
		return ctx.withErrContext(err)
	}
	pe, lerr := lowerPLpgSQLExpr(e, f)
	if lerr != nil {
		if parser.HasSubquery(&parser.SelectStmt{Targets: []parser.ResTarget{{Expr: e}}}) { // runs as a query
			return ctx.inErrContext(src, func() error { return err })
		}
		return ctx.withErrContext(err)
	}
	if _, ok := pe.(*optimizer.StringConst); !ok && strings.HasPrefix(ee.Message, "malformed array literal") {
		return ctx.withErrContext(err) // a number has no cast to an array, so it goes through text at run
	}
	out := *ee
	out.Pos = 0
	// The cast to a length or precision comes after the input function.
	toTypmod := ee.Code == "22001" || ee.Code == "22026" || ee.Message == "numeric field overflow"
	if lit, ok := pe.(*optimizer.StringConst); ok && lit.IsUntyped() && !toTypmod {
		out.Pos, out.AtStart = e.Pos(), e.Pos() == 0
	} else if folded, ferr := optimizer.FoldConstantsIn(f.cat, pe); ferr != nil || !optimizer.IsConst(folded) || !toTypmod && stableInput(ctx, typ) {
		return ctx.withErrContext(err)
	}
	return ctx.inErrContext(src, func() error { return &out })
}

// asQuery runs the query that evaluates e. PostgreSQL adds its text to an error only
// if the expression is no simple one, or if it finds the error when it plans.
func (f *plpgsqlFrame) asQuery(ctx *Context, e parser.Expr, run func() error) error {
	src := f.exprContext(e)
	if src == nil {
		return run()
	}
	return ctx.inErrContext(src, run)
}

func (e *ExecError) hasPosition() bool { return e.Pos > 0 || e.AtStart && e.InternalQuery == "" }

// errorInBody is function_parse_error_transpose: err has a position in the body of a
// routine, and gets the one in the statement that has the body as a literal.
func errorInBody(ctx *Context, body string, err error) error {
	ee, ok := err.(*ExecError)
	if !ok {
		return err
	}
	out := *ee
	if at, found := positionInLiteral(ctx.QueryText, body, ee.Pos); found {
		out.Pos = at
	} else {
		out.InternalQuery, out.InternalPos, out.Pos, out.AtStart = body, ee.Pos, 0, ee.Pos == 0
	}
	return &out
}

// positionInLiteral is match_prosrc_to_query: where the byte at pos of the value of a
// literal stands in query, if only one literal has that value.
func positionInLiteral(query, value string, pos int) (at int, found bool) {
	for i := 0; i < len(query); i++ {
		p := -1
		switch query[i] {
		case '$':
			if rest, ok := strings.CutPrefix(query[i+1:], value); ok && strings.HasPrefix(rest, "$") {
				p = i + 1 + pos
			}
		case '\'':
			if n, ok := positionInQuoted(query[i+1:], value, pos); ok {
				p = i + 1 + n
			}
		}
		if p >= 0 {
			if found {
				return 0, false
			}
			at, found = p, true
		}
	}
	return at, found
}

// positionInQuoted is match_prosrc_to_literal, for a literal without its first quote.
func positionInQuoted(literal, value string, pos int) (int, bool) {
	j, at := 0, 0
	for i := 0; i < len(value); i++ {
		if i == pos {
			at = j
		}
		if j < len(literal) && literal[j] == '\\' {
			j++
		} else if strings.HasPrefix(literal[j:], "''") {
			j++
		} else if j < len(literal) && literal[j] == '\'' {
			return 0, false
		}
		if j >= len(literal) || literal[j] != value[i] {
			return 0, false
		}
		j++
	}
	if pos >= len(value) {
		at = j
	}
	rest := literal[min(j, len(literal)):]
	return at, strings.HasPrefix(rest, "'") && !strings.HasPrefix(rest, "''")
}

// compileErrorAtCreate is compileError with the position in the statement that has body
// (plpgsql_compile_error_callback).
func compileErrorAtCreate(ctx *Context, se *plpgsql.SyntaxError, name, body string) error {
	ee := compileError(se, name, body)
	if se.NoPos {
		return ee
	}
	ee.Context, ee.Pos = se.Context, se.Pos
	return errorInBody(ctx, body, ee)
}

// sqlBodyError is the error of a call of r whose body cannot be parsed.
func sqlBodyError(ctx *Context, r *catalog.Routine, err error, pos int) error {
	var se *parser.SyntaxError
	if !errors.As(err, &se) {
		return &ExecError{Code: "42601", Pos: pos, Message: "invalid SQL body for " + r.QualifiedName() + ": " + err.Error()}
	}
	ee := syntaxError(err).(*ExecError)
	ee.Context = (&sqlFunctionContext{routine: r}).errContext(ctx, ee)
	return ctx.withErrContext(ee)
}
