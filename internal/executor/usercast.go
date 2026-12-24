package executor

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// evalArrayCoerce is ExecEvalArrayCoerceExpr: x.Elem converts each element of v.
func evalArrayCoerce(ctx *Context, x *optimizer.CastExpr, v Datum) (Datum, error) {
	if v.IsNull() {
		return NullDatum, nil
	}
	text := strings.TrimSpace(v.StringValue())
	bounds := ""
	if strings.HasPrefix(text, "[") {
		if eq := strings.IndexByte(text, '='); eq >= 0 {
			bounds, text = text[:eq+1], text[eq+1:]
		}
	}
	from := optimizer.ExprType(x.Operand)
	from = catalog.Type{Name: strings.TrimSuffix(from.Name, "[]"), Args: from.Args}
	to := catalog.Type{Name: strings.TrimSuffix(x.TargetType, "[]")}
	var b strings.Builder
	b.WriteString(bounds)
	if err := coerceArrayElems(ctx, x, from, to, text, &b); err != nil {
		return NullDatum, err
	}
	return NewStringDatum(b.String()), nil
}

func coerceArrayElems(ctx *Context, x *optimizer.CastExpr, from, to catalog.Type, text string, b *strings.Builder) error {
	delim := array.ElemDelim(to.Name)
	if len(text) >= 2 && arrayLiteralHasNestedBrace(text[1:len(text)-1]) {
		b.WriteByte('{')
		for i, sub := range splitArrayElements(text) {
			if i > 0 {
				b.WriteByte(delim)
			}
			if err := coerceArrayElems(ctx, x, from, to, sub, b); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	}
	b.WriteByte('{')
	for i, e := range parseTextArrayElemsDelim(text, array.ElemDelim(from.Name)) {
		if i > 0 {
			b.WriteByte(delim)
		}
		d := NullDatum
		if e.Quoted || !strings.EqualFold(strings.TrimSpace(e.Text), "NULL") {
			var err error
			if d, err = typedFieldInput(ctx, from, e.Text, x.Pos()); err != nil {
				return err
			}
		}
		d, err := evalWithCaseTest(ctx, x.Elem, d)
		if err != nil {
			return err
		}
		if d.IsNull() {
			b.WriteString("NULL")
			continue
		}
		b.WriteString(quoteArrayTextElem(fieldText(ctx, to, d)))
	}
	b.WriteByte('}')
	return nil
}

// evalWithCaseTest evaluates e, in which a CaseTestExpr is the value v.
func evalWithCaseTest(ctx *Context, e optimizer.Expr, v Datum) (Datum, error) {
	defer func(was Datum) { ctx.caseTest = was }(ctx.caseTest)
	ctx.caseTest = v
	return evalExprSlot(e, nil, ctx)
}

// userCast converts v by the user's cast between the two types. done is false if there
// is none that applies in this context.
func userCast(ctx *Context, v Datum, from, to catalog.Type, cc parsefunc.CoercionContext) (out Datum, done bool, err error) {
	cat := ctxPlanCatalog(ctx)
	if from.Name == "" || to.Name == "" || !optimizer.HasUserCasts(cat) {
		return v, false, nil
	}
	target := to.Name
	if to.IsArray && !strings.HasSuffix(target, "[]") {
		target += "[]"
	}
	e, user, err := optimizer.CastOfValue(cat, from, target, to.Args, cc)
	if err != nil {
		return NullDatum, true, planErrorAsExec(err)
	}
	if !user {
		return v, false, nil
	}
	out, err = evalWithCaseTest(ctx, e, v)
	return out, true, err
}

// EvalWithUserCast evaluates e, an argument of EXECUTE, for a parameter of type typ. done
// is false if it needs no cast that a user made.
func EvalWithUserCast(ctx *Context, e parser.Expr, typ string) (v Datum, done bool, err error) {
	if typ == "" || !optimizer.HasUserCasts(ctxPlanCatalog(ctx)) {
		return NullDatum, false, nil
	}
	v, from, err := evalExprViaSQL(e, ctx)
	if err != nil {
		return NullDatum, false, err
	}
	return userCast(ctx, v, from, catalog.Type{Name: strings.ToLower(typ)}, parsefunc.CoerceAssignment)
}

// takesRowByFields reports whether PL/pgSQL assigns a row to typ field by field, which no
// cast changes (exec_move_row).
func takesRowByFields(ctx *Context, typ catalog.Type) bool {
	if typ.IsArray {
		return false
	}
	_, ok := compositeCastTarget(ctx, typ.Name)
	return ok
}

// viewsUsing returns the views and materialized views for which uses is true. Only those
// are planned whose text can be concerned.
func viewsUsing(ctx *Context, im *catalog.InMemory, db uint32, uses func(*catalog.Table, optimizer.Uses) bool, can func(def string) bool) (out []*catalog.Table) {
	for _, v := range slices.Concat(im.AllTables(db), im.AllUserViews(db)) {
		if v.View == nil || !can(v.ViewDef) {
			continue
		}
		if u, err := optimizer.UsesOf(v.View, ctxPlanCatalog(ctx)); err == nil && uses(v, u) {
			out = append(out, v)
		}
	}
	return out
}

// mayCall reports whether a view with the text def can call r: by its name, or by a
// cast or an operator that it is the function of.
func mayCall(im *catalog.InMemory, db uint32, def string, r *catalog.Routine) bool {
	if strings.HasPrefix(def, "({") || strings.Contains(strings.ToLower(def), strings.ToLower(r.Name)) {
		return true
	}
	for _, c := range im.ListCasts(db) {
		if c.FuncOID == r.OID {
			return true
		}
	}
	for _, o := range im.ListUserOperators(db) {
		if o.FuncOID == r.OID {
			return true
		}
	}
	return false
}

// viewsKeepCast refuses to drop a cast that a view needs. The view of PostgreSQL holds
// the call that the cast became; goopg's holds the text, which has no meaning without it.
func viewsKeepCast(ctx *Context, im *catalog.InMemory, c *catalog.Cast) error {
	source, target := c.TypeOIDs()
	views := viewsUsing(ctx, im, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), func(_ *catalog.Table, u optimizer.Uses) bool {
		return slices.Contains(u.Casts, [2]uint32{source, target})
	}, func(string) bool { return true })
	if len(views) == 0 {
		return nil
	}
	detail := make([]string, len(views))
	for i, v := range views {
		detail[i] = relationDependencyDesc(v) + " uses the " + castDependencyDesc(ctx, c)
	}
	return &ExecError{Code: "0A000", Message: "dropping a cast that views use is not supported",
		Detail: strings.Join(detail, "\n"), Hint: "Drop the views first."}
}
