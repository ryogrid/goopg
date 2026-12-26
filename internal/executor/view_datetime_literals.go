package executor

import (
	"cmp"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// PG turns `t = '2020-01-01 00:00'` into a timestamptz Const during parse
// analysis of CREATE VIEW or of a CHECK, default, index or policy, under the
// TimeZone and DateStyle of the session that makes it; the stored tree keeps
// that instant for every other session. goopg stores the source text and reads
// it again at each use, so the date/time literals in it are replaced by their
// values, printed in ISO style so that they read back the same under any
// DateStyle (a timestamptz carries its offset).

type literalRewrite struct {
	start, end int // byte span of the quoted literal
	text       string
}

// literalRewriter collects the date/time literals of sql.
type literalRewriter struct {
	ctx   *Context
	types *parsefunc.Catalog
	sql   string
	found []literalRewrite
	seen  map[int]bool
	// change replaces the date/time values by another change of a value of a type.
	change func(typ uint32, text string) (string, bool)
}

// literalPad stands before the text: a plan also has literals of views, functions
// and constraints that the text uses, with their positions in other texts.
var literalPad = strings.Repeat(" ", 1<<16)

func newLiteralRewriter(ctx *Context, sql string) *literalRewriter {
	return &literalRewriter{ctx: ctx, types: functionCatalog(ctx), sql: literalPad + sql, seen: map[int]bool{}}
}

// own says that pos is one in the text.
func (r *literalRewriter) own(pos int) bool { return pos >= len(literalPad) && pos < len(r.sql) }

// literalSettings are the settings under which the session reads its literals.
func literalSettings(ctx *Context) optimizer.PlannerSettings {
	settings := optimizer.DefaultPlannerSettings()
	settings.TimeZone = timeZoneFromCtx(ctx)
	settings.DateStyle = "ISO, " + dateStyleOrder(ctx)
	settings.LiteralClock = nowFromCtx(ctx)
	if ctx.GetSetting != nil {
		settings.IntervalStyle, _ = ctx.GetSetting("intervalstyle")
	}
	if set := abbrevSetFromCtx(ctx); set != "" {
		settings.TimezoneAbbreviations = set
	}
	return settings
}

func (r *literalRewriter) settings() optimizer.PlannerSettings {
	settings := literalSettings(r.ctx)
	if r.change != nil {
		settings.Literals = r
	}
	return settings
}

// TypedLiteral is of optimizer.LiteralWatcher.
func (r *literalRewriter) TypedLiteral(pos int, typ, text string) { r.note(pos, typ, text) }

// visit notes e, which optimizer.CanonicalizeExprLiterals has seen, if it is such
// a literal.
func (r *literalRewriter) visit(e optimizer.Expr) {
	switch x := e.(type) {
	case *optimizer.BinaryOp:
		if r.change != nil {
			for _, pair := range [][2]optimizer.Expr{{x.Left, x.Right}, {x.Right, x.Left}} {
				if sc, ok := pair[0].(*optimizer.StringConst); ok {
					r.noteAs(sc, optimizer.ExprType(pair[1]))
				}
			}
		}
	case *optimizer.TypedStringLit:
		r.note(x.Pos(), x.Type, x.Value)
	case *optimizer.CastExpr:
		if sc, ok := x.Operand.(*optimizer.StringConst); ok {
			r.note(sc.Pos(), x.TargetType, sc.Value)
		}
	case *optimizer.InExpr:
		if x.Quantified && !x.SplicedArray && len(x.List) == 1 {
			if sc, ok := x.List[0].(*optimizer.StringConst); ok {
				if t := optimizer.ExprType(x.Operand); !t.IsArray {
					r.note(sc.Pos(), t.Name+"[]", sc.Value)
				}
			}
		} else if r.change != nil && !x.Quantified {
			for _, item := range x.List {
				if sc, ok := item.(*optimizer.StringConst); ok {
					r.noteAs(sc, optimizer.ExprType(x.Operand))
				}
			}
		}
	}
}

func (r *literalRewriter) noteAs(sc *optimizer.StringConst, t catalog.Type) {
	name := t.Name
	if t.IsArray {
		name += "[]"
	}
	r.note(sc.Pos(), name, sc.Value)
}

// note puts value, or what the literal at pos is as a value of typ, in its place.
func (r *literalRewriter) note(pos int, typ, value string) {
	if !r.own(pos) || r.seen[pos] {
		return
	}
	_, _, old, ok := quotedLiteralAt(r.sql, pos)
	if !ok {
		return
	}
	if r.change != nil || !isDateTimeLiteralType(typ) {
		if value, ok = r.value(typ, old); !ok {
			return
		}
	}
	r.put(pos, value)
}

// put puts value in the place of the literal at pos.
func (r *literalRewriter) put(pos int, value string) {
	if !r.own(pos) || r.seen[pos] {
		return
	}
	start, end, old, ok := quotedLiteralAt(r.sql, pos)
	if !ok || old == value {
		return
	}
	r.seen[pos] = true
	r.found = append(r.found, literalRewrite{start: start, end: end, text: "'" + strings.ReplaceAll(value, "'", "''") + "'"})
}

// value is the literal text as typ prints it, if a value of typ has dates or
// times in it.
func (r *literalRewriter) value(typ, text string) (string, bool) {
	name, isArray := strings.CutSuffix(typ, "[]")
	oid := r.types.TypeOID(catalog.Type{Name: name, IsArray: isArray})
	if oid != 0 && r.change != nil {
		return r.change(oid, text)
	}
	if oid == 0 || !r.hasTime(oid) {
		return "", false
	}
	c := *r.ctx
	settings := literalSettings(r.ctx)
	c.GetSetting = func(name string) (string, bool) {
		if strings.EqualFold(name, "datestyle") {
			return settings.DateStyle, true
		}
		if r.ctx.GetSetting == nil {
			return "", false
		}
		return r.ctx.GetSetting(name)
	}
	if base := r.types.GetBaseType(oid); base != oid {
		typ = r.types.GoopgTypeName(base)
	}
	if isDateTimeLiteralType(typ) {
		if typ == "interval" {
			return parser.PinIntervalBody(text, strings.EqualFold(settings.IntervalStyle, "sql_standard")), true
		}
		out, _, _, ok := canonicalDateTimeLiteral(typ, text, settings)
		return out, ok
	}
	out, ok, err := inputLiteral(&c, catalog.Type{Name: typ}, text, 0)
	return out, ok && err == nil
}

// hasTime says that a value of the type is, or is made of, dates or times.
func (r *literalRewriter) hasTime(oid uint32) bool {
	oid = r.types.GetBaseType(oid)
	if elem := r.types.GetElementType(oid); elem != 0 {
		return r.hasTime(elem)
	}
	t := r.types.Type(oid)
	if t == nil {
		return false
	}
	switch t.Name {
	case "tsrange", "tstzrange", "daterange", "tsmultirange", "tstzmultirange", "datemultirange":
		return true
	}
	return isDateTimeLiteralType(t.Name)
}

// result is the text with the values; ok is false if nothing changed.
func (r *literalRewriter) result() (string, bool) {
	if len(r.found) == 0 {
		return "", false
	}
	sort.Slice(r.found, func(i, j int) bool { return r.found[i].start > r.found[j].start })
	out, last := r.sql, len(r.sql)+1
	for _, l := range r.found {
		if l.end > last { // overlapping spans: give up rather than guess
			return "", false
		}
		out = out[:l.start] + l.text + out[l.end:]
		last = l.start
	}
	return out[len(literalPad):], true
}

// bindViewDateTimeLiterals returns the text of a view with the values of its
// literals, and its parse; ok is false when nothing changed or the result could
// not be verified, in which case the caller keeps the original text and query.
func bindViewDateTimeLiterals(ctx *Context, rawDef string, cat catalog.Catalog) (string, *parser.SelectStmt, bool) {
	if ctx == nil || !strings.Contains(rawDef, "'") {
		return "", nil, false
	}
	return newLiteralRewriter(ctx, rawDef).view(cat)
}

func (r *literalRewriter) view(cat catalog.Catalog) (string, *parser.SelectStmt, bool) {
	sel := parseView(r.sql)
	if sel == nil {
		return "", nil, false
	}
	plan, err := optimizer.PlanWithSettings(sel, optimizer.WithSchemaOnly(cat), r.settings())
	if r.change != nil {
		r.viewQuery()
	} else if err != nil || plan == nil {
		return "", nil, false
	}
	if err == nil && plan != nil {
		optimizer.WalkPlanExprsDeep(plan, r.visit)
	}
	out, ok := r.result()
	if !ok {
		return "", nil, false
	}
	if sel = parseView(out); sel == nil {
		return "", nil, false
	}
	return out, sel, true
}

// viewQuery notes the literals that the plan keeps as text, as far as the text of
// the view is made from a tree.
func (r *literalRewriter) viewQuery() {
	im, ok := underlyingInMemory(r.ctx.Catalog)
	sel := parseView(r.sql)
	if !ok || sel == nil {
		return
	}
	d := &viewDeparser{cat: im, db: catalog.NamespaceDBOid(r.ctx.CurrentDatabaseOid), visible: func(string, string) bool { return true }, ok: true}
	d.printer = &exprPrinter{ctx: r.ctx, column: d.columnType, literal: r.noteOID}
	d.selectQuery(sel, nil)
}

func (r *literalRewriter) noteOID(pos int, typ uint32, text string) {
	if value, ok := r.value(r.types.GoopgTypeName(typ), text); ok {
		r.put(pos, value)
	}
}

// bindExprLiterals does the same for an expression over the relations of scope.
func bindExprLiterals(ctx *Context, sql string, scope exprScope) string {
	if !strings.Contains(sql, "'") {
		return sql
	}
	return newLiteralRewriter(ctx, sql).expr(scope)
}

func (r *literalRewriter) expr(scope exprScope) string {
	ctx, sql := r.ctx, r.sql[len(literalPad):]
	e, err := parser.ParseExpr(r.sql)
	if err != nil {
		return sql
	}
	x, err := optimizer.ResolveExprOver(e, optimizer.WithSchemaOnly(ctxPlanCatalog(ctx)), "", scope.tables, scope.aliases)
	if err == nil {
		optimizer.CanonicalizeExprLiterals(x, literalSettings(ctx))
		optimizer.WalkExprDeep(x, r.visit)
	} else if r.change == nil {
		return sql
	}
	// The branches of CASE and the arguments of some functions keep their literals
	// as text in x.
	p := tableExprPrinter(ctx, nil, false)
	p.column = func(c *parser.ColumnRef) (uint32, int32, string, bool) {
		for i, tbl := range scope.tables {
			if c.Table == "" || c.Table == cmp.Or(scope.aliases[i], tbl.Name) {
				if typ, typmod, name, ok := tableColumn(ctx, tbl, c); ok {
					return typ, typmod, name, true
				}
			}
		}
		return 0, 0, "", false
	}
	p.literal = r.noteOID
	_, _ = p.analyze(e)
	out, ok := r.result()
	if !ok {
		return sql
	}
	if _, err := parser.ParseExpr(out); err != nil {
		return sql
	}
	return out
}

// bindBodyLiterals does it for the body of an SQL function that is not a string.
func bindBodyLiterals(ctx *Context, r *catalog.Routine) {
	if !r.BeginAtomic && !r.IsReturnForm || !strings.Contains(r.Body, "'") {
		return
	}
	r.Body = newLiteralRewriter(ctx, r.Body).body(r)
}

func (w *literalRewriter) body(r *catalog.Routine) string {
	ctx := w.ctx
	stmts, err := parser.Parse(w.sql)
	if err != nil {
		return r.Body
	}
	types, names := routineInputParams(r)
	child := *ctx
	bindRoutineScope(&child, r, types)
	for _, stmt := range stmts {
		switch stmt.(type) {
		case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
			bound := bindSQLFuncParams(&child, stmt, r.Name, names)
			w.statement(bound, ctxPlanCatalog(&child))
		}
	}
	if out, ok := w.result(); ok {
		if _, err := parser.Parse(out); err == nil {
			return out
		}
	}
	return r.Body
}

func (r *literalRewriter) statement(stmt parser.Stmt, cat catalog.Catalog) {
	if plan, err := optimizer.PlanWithSettings(stmt, optimizer.WithSchemaOnly(cat), r.settings()); err == nil {
		optimizer.WalkStatementExprs(plan, r.visit)
	}
}

// bindDefaultLiteral does it for a default that is only a literal: its type is
// that of the column.
func bindDefaultLiteral(ctx *Context, e parser.Expr, typ catalog.Type) parser.Expr {
	lit, ok := e.(*parser.StringConst)
	if !ok || lit.BitString {
		return e
	}
	r := newLiteralRewriter(ctx, "")
	name := typ.Name
	if typ.IsArray {
		name += "[]"
	}
	if value, ok := r.value(name, lit.Value); ok && value != lit.Value {
		return parser.NewStringConst(lit.Pos(), value)
	}
	return e
}

// quotedLiteralAt finds the plain single-quoted string literal a literal
// node at pos stands for — at pos itself, or after a type name (`timestamptz
// '...'`) — and returns its span and decoded value.
func quotedLiteralAt(s string, pos int) (start, end int, value string, ok bool) {
	i := pos
	for i < len(s) && i < pos+64 && s[i] != '\'' {
		c := s[i]
		if c == ';' || c == ',' || c == ')' || c == '(' || c == '"' || c == '$' {
			return 0, 0, "", false
		}
		i++
	}
	if i >= len(s) || s[i] != '\'' {
		return 0, 0, "", false
	}
	if i > 0 && (s[i-1] == 'E' || s[i-1] == 'e' || s[i-1] == '&' || s[i-1] == 'B' || s[i-1] == 'X' || s[i-1] == 'b' || s[i-1] == 'x') {
		return 0, 0, "", false // escape, Unicode and bit strings are not rewritten
	}
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		if s[j] == '\'' {
			if j+1 < len(s) && s[j+1] == '\'' {
				b.WriteByte('\'')
				j++
				continue
			}
			return i, j + 1, b.String(), true
		}
		b.WriteByte(s[j])
	}
	return 0, 0, "", false
}

func isDateTimeLiteralType(t string) bool {
	switch t {
	case "date", "time", "timetz", "timestamp", "timestamptz", "interval",
		"time without time zone", "time with time zone",
		"timestamp without time zone", "timestamp with time zone":
		return true
	}
	return false
}

// dateStyleOrder is the input field order of the session DateStyle (MDY,
// DMY or YMD).
func dateStyleOrder(ctx *Context) string {
	style := "ISO, MDY"
	if ctx != nil && ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting("datestyle"); ok && v != "" {
			style = v
		}
	}
	up := strings.ToUpper(style)
	for _, o := range []string{"DMY", "YMD", "MDY"} {
		if strings.Contains(up, o) {
			return o
		}
	}
	if strings.Contains(up, "EURO") {
		return "DMY"
	}
	return "MDY"
}
