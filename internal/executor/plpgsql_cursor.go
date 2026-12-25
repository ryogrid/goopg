package executor

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// Portals are the cursors of a session (portalmem.c and the cursors of spi.c).
type Portals interface {
	// Open opens the planned query sql as the cursor name, for which it makes a name if it
	// is empty.
	Open(ctx *Context, name string, plan optimizer.Node, stmt parser.Stmt, sql string, options parser.CursorOptions) (string, error)
	Exists(name string) bool
	// Fetch returns the rows that f passes, of which n is the number.
	Fetch(ctx *Context, f *parser.FetchStmt) (rows []Row, n int, cols optimizer.Schema, err error)
	Close(name string) error
	// Pin keeps a cursor from being closed until the function that it returns is called.
	Pin(name string) (unpin func())
	// Next returns up to n rows more and forgets them.
	Next(ctx *Context, name string, n int) ([]Row, optimizer.Schema, error)
	// HoldPinned is HoldPinnedPortals.
	HoldPinned(ctx *Context) error
}

// plCursor is what a bound cursor needs to be opened.
type plCursor struct {
	decl *plpgsql.CursorDecl
	args []*plVariable
	// scopes are those of its query.
	scopes []plScope
}

func (f *plpgsqlFrame) declareCursor(d *plpgsql.Declaration, ctx *Context) *plCursor {
	c := &plCursor{decl: d.Cursor, scopes: slices.Clone(f.scopes)}
	own := plScope{label: d.Name}
	for _, a := range d.Cursor.Args {
		typ := catalogTypeFromColumnType(a.Type)
		if a.TypeOf != nil {
			typ = f.referenced[a]
		}
		v := f.local(a, typ, NullDatum)
		v.fields = fieldsOfType(ctx, typ)
		c.args = append(c.args, v)
		own.vars = append(own.vars, shown{name: a.Name, v: v})
	}
	c.scopes = append(c.scopes, own)
	return c
}

// within runs fn with the variables that can be seen in scopes.
func (f *plpgsqlFrame) within(scopes []plScope, fn func() error) error {
	names, old := f.names, f.scopes
	defer func() { f.names, f.scopes = names, old }()
	f.names, f.scopes = map[string]*plVariable{}, scopes
	for _, s := range scopes {
		for _, n := range s.vars {
			f.names[n.name] = n.v
		}
	}
	return fn()
}

// newCursorName is the name that the variable gives to a cursor that is opened, empty if
// the variable is null. The name must not be in use.
func (f *plpgsqlFrame) newCursorName(ctx *Context, v *plVariable) (string, error) {
	if ctx.Portals == nil {
		return "", &ExecError{Code: "0A000", Message: "cursors need a session"}
	}
	d := f.values[v.slot]
	if d.IsNull() {
		return "", nil
	}
	name := d.StringValue()
	if ctx.Portals.Exists(name) {
		return "", &ExecError{Code: "42P03", Message: fmt.Sprintf("cursor \"%s\" already in use", name)}
	}
	return name, nil
}

// cursorName is the name of the open cursor that a variable has.
func (f *plpgsqlFrame) cursorName(ctx *Context, variable string) (string, error) {
	v := f.variable(variable)
	if v == nil {
		return "", &ExecError{Code: "42601", Message: fmt.Sprintf("\"%s\" is not a known variable", variable)}
	}
	d := f.values[v.slot]
	if d.IsNull() {
		_, variable = plpgsql.CutLabel(variable)
		return "", &ExecError{Code: "22004", Message: fmt.Sprintf("cursor variable \"%s\" is null", variable)}
	}
	name := d.StringValue()
	if ctx.Portals == nil || !ctx.Portals.Exists(name) {
		return "", &ExecError{Code: "34000", Message: fmt.Sprintf("cursor \"%s\" does not exist", name)}
	}
	return name, nil
}

// openCursor is exec_stmt_open.
func (f *plpgsqlFrame) openCursor(s *plpgsql.OpenStmt, ctx *Context) error {
	v := f.variable(s.Cursor)
	if v == nil {
		return &ExecError{Code: "42601", Message: fmt.Sprintf("\"%s\" is not a known variable", s.Cursor)}
	}
	name, err := f.newCursorName(ctx, v)
	if err != nil {
		return err
	}
	var opened string
	switch {
	case s.Execute != nil:
		var sql string
		var at *spiContext
		if sql, at, err = dynamicSQL(ctx, s.Execute, f); err != nil {
			return err
		}
		defer hideParams(ctx)()
		opened, err = f.openQuery(ctx, name, sql, at, s.Options, true)
	case s.Query != "":
		opened, err = f.openQuery(ctx, name, s.Query, sqlStatementContext(s.Query), s.Options, false)
	default:
		opened, err = f.openBound(ctx, name, v, s.Args)
	}
	if err == nil && name == "" {
		err = f.nameCursor(ctx, s.Cursor, v, opened)
	}
	return err
}

// nameCursor stores the name that a cursor got.
func (f *plpgsqlFrame) nameCursor(ctx *Context, variable string, v *plVariable, name string) error {
	if v.constant {
		_, variable = plpgsql.CutLabel(variable)
		return &ExecError{Code: "22005", Message: fmt.Sprintf("variable \"%s\" is declared CONSTANT", variable)}
	}
	return f.setVariable(ctx, v.slot, variable, NewStringDatum(name))
}

func (f *plpgsqlFrame) openBound(ctx *Context, name string, v *plVariable, args []parser.Expr) (string, error) {
	c := v.cursor
	if c == nil || len(args) != len(c.args) {
		return "", &ExecError{Code: "42601", Message: "arguments given for cursor without arguments"}
	}
	values := make([]Datum, len(args))
	for i, a := range args {
		typ := f.types[c.args[i].slot]
		d, err := evalPLpgSQLAssigned(a, typ, f, ctx, true)
		if err == nil {
			d, err = plpgsqlAssignCoerce(d, typ, 0, "argument", ctx)
		}
		if err != nil {
			return "", err
		}
		values[i] = d
	}
	for i, d := range values {
		f.values[c.args[i].slot] = d
	}
	var opened string
	err := f.within(c.scopes, func() (err error) {
		opened, err = f.openQuery(ctx, name, c.decl.Query, sqlStatementContext(c.decl.Query), c.decl.Options, false)
		return err
	})
	return opened, err
}

// openQuery is SPI_cursor_open_internal.
func (f *plpgsqlFrame) openQuery(ctx *Context, name, sql string, at *spiContext, options parser.CursorOptions, dynamic bool) (string, error) {
	stmt, plan, err := f.planQuery(ctx, sql, at, options, dynamic, planCursor)
	if err != nil {
		return "", err
	}
	return ctx.Portals.Open(ctx, name, plan, stmt, sql, options)
}

// planQuery plans the query of a cursor with the given function.
func (f *plpgsqlFrame) planQuery(ctx *Context, sql string, at *spiContext, options parser.CursorOptions, dynamic bool, planner func(*Context, parser.Stmt) (optimizer.Node, error)) (stmt parser.Stmt, plan optimizer.Node, err error) {
	f.bindCatalog(ctx)
	var refused error
	err = ctx.inErrContext(at, func() error {
		parse := f.parse
		if dynamic {
			parse = func(sql string) ([]parser.Stmt, error) { return parser.Parse(sql) }
		}
		stmts, err := parse(sql)
		if err != nil {
			return syntaxError(err)
		}
		if len(stmts) != 1 {
			refused = &ExecError{Code: "42P11", Message: "cannot open multi-query plan as cursor"}
			return nil
		}
		if stmt = stmts[0]; dynamic {
			err = refuseParams(stmt, sql)
		} else {
			stmt, err = f.bindStatement(ctx, stmt)
		}
		if err != nil {
			return err
		}
		if plan, err = planner(ctx, stmt); err != nil {
			return err
		}
		if tag := noTuplesTag(stmt, plan); tag != "" {
			refused = &ExecError{Code: "42P11", Message: "cannot open " + tag + " query as cursor"}
		}
		if sel, ok := stmt.(*parser.SelectStmt); ok && options&parser.CursorScroll != 0 && len(sel.Locking) > 0 {
			return &ExecError{Code: "0A000", Message: "DECLARE SCROLL CURSOR ... FOR UPDATE/SHARE is not supported", Detail: "Scrollable cursors must be READ ONLY."}
		}
		return nil
	})
	return stmt, plan, firstError(err, refused)
}

// planCursor plans a query that is not run at once, so it is not parallel.
func planCursor(ctx *Context, stmt parser.Stmt) (optimizer.Node, error) {
	c := *ctx
	c.PlannerSettings = func() optimizer.PlannerSettings {
		ps := optimizer.DefaultPlannerSettings()
		if ctx.PlannerSettings != nil {
			ps = ctx.PlannerSettings()
		}
		return CursorSettings(ctx, ps)
	}
	node, err := planNested(&c, stmt)
	ctx.Snap, ctx.lockedTables = c.Snap, c.lockedTables
	return node, err
}

// fetch is exec_stmt_fetch.
func (f *plpgsqlFrame) fetch(s *plpgsql.FetchStmt, ctx *Context) error {
	name, err := f.cursorName(ctx, s.Cursor)
	if err != nil {
		return err
	}
	how := &parser.FetchStmt{CursorName: name, Direction: s.Direction, Count: s.Count, Move: s.Move}
	if s.Expr != nil {
		int4 := catalog.Type{Name: "int4"}
		d, err := evalPLpgSQLAssigned(s.Expr, int4, f, ctx, true)
		if err == nil {
			d, err = plpgsqlAssignCoerce(d, int4, 0, "count", ctx)
		}
		if err != nil {
			return err
		}
		if d.IsNull() {
			return &ExecError{Code: "22004", Message: "relative or absolute cursor position is null"}
		}
		how.Count = d.Int
	}
	rows, n, cols, err := ctx.Portals.Fetch(ctx, how)
	if err != nil {
		return err
	}
	if !s.Move {
		var row Row
		if len(rows) > 0 {
			row = rows[0]
		}
		if err := f.assignRow(ctx, s.Into, row, cols); err != nil {
			return err
		}
	}
	f.found, f.rowCount = n > 0, int64(n)
	return nil
}

// forQuery is exec_stmt_fors and exec_stmt_dynfors.
func (f *plpgsqlFrame) forQuery(s *plpgsql.ForSelectStmt, r *catalog.Routine, ctx *Context) (Datum, controlFlow, error) {
	next, end, err := f.openLoop(s, ctx)
	if err != nil {
		return Datum{}, flowNone, err
	}
	defer end()
	found := false
	for n := 10; ; n = 50 {
		if ctx.PLpgSQLCommitChain != nil {
			n = 1 // the transaction may end in the loop
		}
		rows, cols, err := next(ctx, n)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if len(rows) == 0 {
			if !found {
				if err := f.assignRow(ctx, s.Targets, nil, cols); err != nil {
					return Datum{}, flowNone, err
				}
			}
			f.found = found
			return Datum{}, flowNone, nil
		}
		for _, row := range rows {
			found = true
			if err := f.assignRow(ctx, s.Targets, row, cols); err != nil {
				return Datum{}, flowNone, err
			}
			d, flow, err := executePLpgSQLStmtList(s.Body, r, f, ctx)
			if err != nil {
				return Datum{}, flowNone, err
			}
			if leave, out := f.loopFlow(s.Label, flow); leave {
				f.found = true
				return d, out, nil
			}
		}
	}
}

type nextRows func(ctx *Context, n int) ([]Row, optimizer.Schema, error)

// openLoop opens the query of a loop, as a cursor if there is a session.
func (f *plpgsqlFrame) openLoop(s *plpgsql.ForSelectStmt, ctx *Context) (next nextRows, end func(), err error) {
	sql, at := s.SQL, sqlStatementContext(s.SQL)
	dynamic := s.Execute != nil
	if dynamic {
		if sql, at, err = dynamicSQL(ctx, s.Execute, f); err != nil {
			return nil, nil, err
		}
		defer hideParams(ctx)()
	}
	stmt, plan, err := f.planQuery(ctx, sql, at, 0, dynamic, planNested)
	if err != nil {
		return nil, nil, err
	}
	// A statement that changes rows runs to its end, triggers included, before the first
	// row is seen (PORTAL_ONE_RETURNING).
	if ctx.Portals == nil || ChangesRows(stmt) {
		return allRows(ctx, plan)
	}
	name, err := ctx.Portals.Open(ctx, "", plan, stmt, sql, 0)
	if err != nil {
		return nil, nil, err
	}
	unpin := ctx.Portals.Pin(name)
	return func(ctx *Context, n int) ([]Row, optimizer.Schema, error) { return ctx.Portals.Next(ctx, name, n) },
		func() {
			unpin()
			_ = ctx.Portals.Close(name)
		}, nil
}

func allRows(ctx *Context, plan optimizer.Node) (nextRows, func(), error) {
	op, err := buildStatementScoped(plan)
	if err != nil {
		return nil, nil, err
	}
	defer op.Close()
	if err := op.Open(ctx); err != nil {
		return nil, nil, err
	}
	var rows []Row
	for {
		slot, err := op.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, cloneRowOwned(slotRow(slot)))
	}
	cols := op.Schema()
	return func(*Context, int) (out []Row, _ optimizer.Schema, _ error) {
		out, rows = rows, nil
		return out, cols, nil
	}, func() {}, nil
}

// forCursor is exec_stmt_forc.
func (f *plpgsqlFrame) forCursor(s *plpgsql.ForCursorStmt, r *catalog.Routine, ctx *Context) (Datum, controlFlow, error) {
	v := f.variable(s.Cursor)
	name, err := f.newCursorName(ctx, v)
	if err != nil {
		return Datum{}, flowNone, err
	}
	opened, err := f.openBound(ctx, name, v, s.Args)
	if err != nil {
		return Datum{}, flowNone, err
	}
	unpin := ctx.Portals.Pin(opened)
	closed := false
	end := func() error {
		if closed {
			return nil
		}
		closed = true
		unpin()
		if err := ctx.Portals.Close(opened); err != nil {
			return err
		}
		if name == "" {
			f.values[v.slot] = NullDatum
		}
		return nil
	}
	defer end()
	if name == "" {
		if err := f.nameCursor(ctx, s.Cursor, v, opened); err != nil {
			return Datum{}, flowNone, err
		}
	}
	f.openScope(s.Label)
	defer f.closeScope()
	f.show(s.Var.Name, f.local(s, catalog.Type{Name: "record"}, NullDatum))
	next := &parser.FetchStmt{CursorName: opened, Count: 1}
	for found := false; ; found = true {
		rows, _, cols, err := ctx.Portals.Fetch(ctx, next)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if len(rows) == 0 {
			if !found { // the record has the columns also then
				err = f.assignRow(ctx, []string{s.Var.Name}, nil, cols)
			}
			f.found = found
			return Datum{}, flowNone, firstError(err, end())
		}
		if err := f.assignRow(ctx, []string{s.Var.Name}, rows[0], cols); err != nil {
			return Datum{}, flowNone, err
		}
		d, flow, err := executePLpgSQLStmtList(s.Body, r, f, ctx)
		if err != nil {
			return Datum{}, flowNone, err
		}
		if leave, out := f.loopFlow(s.Label, flow); leave {
			f.found = true
			return d, out, end()
		}
	}
}

// bindCurrentOf gives WHERE CURRENT OF the name that a cursor variable has.
func (f *plpgsqlFrame) bindCurrentOf(stmt parser.Stmt) (parser.Stmt, error) {
	named := func(cursor string) (string, error) {
		v := f.names[cursor]
		if cursor == "" || v == nil || f.types[v.slot].Name != "refcursor" {
			return cursor, nil
		}
		if d := f.values[v.slot]; !d.IsNull() {
			return d.StringValue(), nil
		}
		return "", &ExecError{Code: "42704", Message: fmt.Sprintf("no value found for parameter %d", v.slot+1)}
	}
	var err error
	switch x := stmt.(type) {
	case *parser.UpdateStmt:
		out := *x
		out.CurrentOf, err = named(x.CurrentOf)
		return &out, err
	case *parser.DeleteStmt:
		out := *x
		out.CurrentOf, err = named(x.CurrentOf)
		return &out, err
	}
	return stmt, nil
}

// CursorSettings are the planner's settings for the query of a cursor: a portal can be
// suspended between two FETCHes, so its plan is not parallel (PerformCursorOpen).
func CursorSettings(ctx *Context, ps optimizer.PlannerSettings) optimizer.PlannerSettings {
	ps.MaxParallelWorkersPerGather = 0
	ps.FirstRows = true
	if ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting("cursor_tuple_fraction"); ok {
			fraction, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			ps.FirstRows = err != nil || fraction < 1 // standard_planner
		}
	}
	return ps
}
