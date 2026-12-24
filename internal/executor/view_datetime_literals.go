package executor

import (
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// M0149-0001h1a81a: a view's date/time literals are read when the view is
// created.
//
// PG turns `t = '2020-01-01 00:00'` into a timestamptz Const during parse
// analysis of CREATE VIEW, under the creating session's TimeZone and
// DateStyle; the stored rule keeps that instant, so selecting from the view
// in another zone compares with the same instant. goopg keeps the view's
// source text and re-plans it at each use, where canonicalizeDateTimeLiterals
// would read the literal in the querying session's zone. The literals are
// therefore rewritten in the stored text at creation: each date/time literal
// the canonicalizer converts under the creating session's settings is
// replaced by the converted text, printed in ISO style so that it reads back
// as the same value under any DateStyle (a timestamptz carries its offset).

type viewLiteralRewrite struct {
	start, end int // byte span of the quoted literal in the view text
	text       string
}

// bindViewDateTimeLiterals returns the view body with its date/time literals
// fixed under the creating session's TimeZone and DateStyle, and its parse;
// ok is false when nothing changed or the rewrite could not be verified, in
// which case the caller keeps the original text and query.
func bindViewDateTimeLiterals(ctx *Context, rawDef string, cat catalog.Catalog) (string, *parser.SelectStmt, bool) {
	if strings.TrimSpace(rawDef) == "" || ctx == nil {
		return "", nil, false
	}
	stmts, err := parser.Parse(rawDef)
	if err != nil || len(stmts) != 1 {
		return "", nil, false
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok {
		return "", nil, false
	}
	plan, err := optimizer.PlanWithSettings(sel, optimizer.WithSchemaOnly(cat), storedLiteralSettings(ctx))
	if err != nil || plan == nil {
		return "", nil, false
	}
	out, ok := rewriteDateTimeLiterals(ctx, cat, rawDef, func(fn func(optimizer.Expr)) { optimizer.WalkPlanExprsDeep(plan, fn) })
	if !ok {
		return "", nil, false
	}
	reparsed, err := parser.Parse(out)
	if err != nil || len(reparsed) != 1 {
		return "", nil, false
	}
	newSel, ok := reparsed[0].(*parser.SelectStmt)
	if !ok {
		return "", nil, false
	}
	return out, newSel, true
}

// storedLiteralSettings are the session's settings for the literals of an object that is
// created now.
func storedLiteralSettings(ctx *Context) optimizer.PlannerSettings {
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

// rewriteDateTimeLiterals puts the values of the date/time literals that walk finds in the
// place of the literals in sql.
func rewriteDateTimeLiterals(ctx *Context, cat catalog.Catalog, sql string, walk func(func(optimizer.Expr))) (string, bool) {
	var rewrites []viewLiteralRewrite
	seen := map[int]bool{}
	iso := *ctx // reads as the session does and writes what every session reads
	iso.GetSetting = func(name string) (string, bool) {
		if strings.EqualFold(name, "datestyle") {
			return "ISO, " + dateStyleOrder(ctx), true
		}
		if ctx.GetSetting == nil {
			return "", false
		}
		return ctx.GetSetting(name)
	}
	convert := func(typ, value string) (string, bool) {
		t := typeFromSpelling(typ)
		v, err := evalCast(NewStringDatum(value), typ, 0, &iso)
		if err != nil || v.IsNull() {
			return "", false
		}
		return recordFieldText(&iso, t, v), true
	}
	optimizer.StoredLiterals(cat, storedLiteralSettings(ctx), walk, convert, func(pos int, value string) {
		if pos < 0 || pos >= len(sql) || seen[pos] {
			return
		}
		start, end, old, ok := quotedLiteralAt(sql, pos)
		if !ok || old == value {
			return
		}
		seen[pos] = true
		rewrites = append(rewrites, viewLiteralRewrite{start: start, end: end, text: "'" + strings.ReplaceAll(value, "'", "''") + "'"})
	})
	if len(rewrites) == 0 {
		return "", false
	}
	sort.Slice(rewrites, func(i, j int) bool { return rewrites[i].start > rewrites[j].start })
	last := len(sql) + 1
	for _, r := range rewrites {
		if r.end > last { // overlapping spans: give up rather than guess
			return "", false
		}
		sql = sql[:r.start] + r.text + sql[r.end:]
		last = r.start
	}
	return sql, true
}

// bindBodyLiterals is bindViewDateTimeLiterals for the body of a routine that is parsed
// at CREATE, with the parameters of r.
func bindBodyLiterals(ctx *Context, body string, r *catalog.Routine) string {
	if !strings.Contains(body, "'") {
		return body
	}
	stmts, err := parser.Parse(body)
	if err != nil {
		return body
	}
	c := *ctx
	c.PlanCatalog = nil
	args, names := routineInputParams(r)
	bindRoutineScope(&c, r, args)
	cat := optimizer.WithSchemaOnly(ctxPlanCatalog(&c))
	text, ok := rewriteDateTimeLiterals(ctx, cat, body, func(fn func(optimizer.Expr)) {
		for _, s := range stmts {
			if plan, err := optimizer.PlanWithSettings(bindSQLFuncParams(&c, s, r.Name, names), cat, storedLiteralSettings(ctx)); err == nil && plan != nil {
				optimizer.WalkStatementExprs(plan, fn)
			}
		}
	})
	if !ok {
		return body
	}
	if _, err := parser.Parse(text); err != nil {
		return body
	}
	return text
}

// bindExprLiterals is bindViewDateTimeLiterals for an expression over scope: a default, a
// condition or the like keeps the values that its literals have when it is made.
func bindExprLiterals(ctx *Context, sql string, scope exprScope) string {
	if !strings.Contains(sql, "'") {
		return sql
	}
	e, err := parser.ParseExpr(sql)
	if err != nil {
		return sql
	}
	cat := optimizer.WithSchemaOnly(optimizer.WithFdwSession(withSchemaUsage(ctx, ctxPlanCatalogBase(ctx)), ctx))
	r, err := optimizer.ResolveExprOver(e, cat, "", scope.tables, scope.aliases)
	if err != nil {
		return sql
	}
	if lit, ok := r.(*optimizer.StringConst); ok { // takes the type of the column
		r = &optimizer.CastExpr{Operand: lit, TargetType: scope.target}
	}
	text, ok := rewriteDateTimeLiterals(ctx, cat, sql, func(fn func(optimizer.Expr)) { optimizer.WalkExprDeep(r, fn) })
	if !ok {
		return sql
	}
	if _, err := parser.ParseExpr(text); err != nil {
		return sql
	}
	return text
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
