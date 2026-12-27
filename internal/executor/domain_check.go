package executor

import (
	"fmt"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// domainChecker holds the constraints of a domain and of the domains below it
// in the order PostgreSQL applies them (load_domaintype_info, typcache.c): NOT
// NULL first, then the checks, those of base domains before those of the domains
// over them and by name within one domain.
type domainChecker struct {
	domain  *catalog.Domain
	base    catalog.Type // the type below all domains, with its typmod
	notNull bool
	checks  []compiledDomainCheck
	enum    []*catalog.EnumType // of value, nil if it is not an enum
	parts   bool                // elements or fields of base have domains, too
}

type compiledDomainCheck struct {
	name string
	expr optimizer.Expr // over one column, value
}

// domainCheckerFor returns the checker of the domain name, nil if name is not a
// domain. It is compiled once per statement.
func domainCheckerFor(ctx *Context, im *catalog.InMemory, name string) (*domainChecker, error) {
	if c, ok := ctx.domainCheckers[name]; ok {
		return c, nil
	}
	c, err := compileDomainChecker(ctx, im, name)
	if err != nil {
		return nil, err
	}
	if ctx.domainCheckers == nil {
		ctx.domainCheckers = map[string]*domainChecker{}
	}
	ctx.domainCheckers[name] = c
	return c, nil
}

func compileDomainChecker(ctx *Context, im *catalog.InMemory, name string) (*domainChecker, error) {
	dom, ok := im.LookupDomain(name, ctx.CurrentDatabaseOid)
	if !ok {
		return nil, nil
	}
	c := &domainChecker{domain: dom}
	var levels []*catalog.Domain
	for d, ok := dom, true; ok && len(levels) < 64; d, ok = im.LookupDomain(d.Base.Name, ctx.CurrentDatabaseOid) {
		levels = append(levels, d)
		c.notNull = c.notNull || d.NotNull
	}
	base, _ := im.DomainBaseType(name, ctx.CurrentDatabaseOid)
	c.base = base
	var err error
	if c.parts, err = usesDomain(ctx, base); err != nil {
		return nil, err
	}
	for i := len(levels) - 1; i >= 0; i-- {
		checks := append([]catalog.DomainCheck(nil), levels[i].Checks...)
		sort.SliceStable(checks, func(a, b int) bool { return checks[a].Name < checks[b].Name })
		for _, ck := range checks {
			if ck.Expr == "" {
				continue
			}
			e, err := compileDomainCheck(ctx, base, ck.Expr)
			if err != nil {
				return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("could not evaluate check constraint %q of domain %s: %v", ck.Name, levels[i].Name, err)}
			}
			c.checks = append(c.checks, compiledDomainCheck{ck.Name, e})
		}
	}
	if et, ok := enumInputType(ctx, base.Name); ok && !base.IsArray {
		c.enum = []*catalog.EnumType{et}
	}
	return c, nil
}

// bindDomainCheck is bindCheck for a domain. It refuses what cannot be evaluated, as
// domainAddCheckConstraint does.
func bindDomainCheck(ctx *Context, sql string, base catalog.Type) (string, error) {
	value := domainValueColumn(ctx, base)
	text, err := bindCheck(ctx, sql, "", value)
	if err != nil || text == "" {
		return text, err
	}
	e, err := compileDomainCheck(ctx, value[0].Type, text)
	if err != nil {
		return "", withoutPosition(err)
	}
	if t, ok := optimizer.ExprResultType(e); ok && (t.IsArray || t.Name != "" && t.Name != "bool" && t.Name != "boolean" && t.Name != optimizer.UnknownTypeName) {
		return "", &ExecError{Code: "42804", Message: "argument of CHECK must be type boolean, not type " + formatTypeWithTypmod(ctx, functionCatalog(ctx).TypeOID(t), -1)}
	}
	return text, nil
}

// compileDomainCheck resolves the text of a CHECK over one column, value.
func compileDomainCheck(ctx *Context, base catalog.Type, text string) (optimizer.Expr, error) {
	stmts, err := parser.Parse("SELECT " + text)
	if err != nil {
		return nil, err
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok || len(sel.Targets) != 1 {
		return nil, fmt.Errorf("not an expression: %s", text)
	}
	over := &catalog.Table{Name: "_chk", Columns: []catalog.Column{{Name: "value", Type: base}}}
	return optimizer.ResolveExprOver(sel.Targets[0].Expr, storedPlanCatalog(ctx), "", []*catalog.Table{over}, []string{""})
}

// check is ExecEvalConstraintNotNull and ExecEvalConstraintCheck. A NULL value
// is checked too: CHECK (VALUE IS NOT NULL) refuses it.
func (c *domainChecker) check(ctx *Context, v Datum) error {
	if c.notNull && v.IsNull() {
		return (&ExecError{
			Code:    "23502",
			Message: fmt.Sprintf("domain %s does not allow null values", formatTypeWithTypmod(ctx, c.domain.OID, -1)),
		}).aboutDomain(ctx, c.domain, "")
	}
	if c.parts && !v.IsNull() {
		if _, err := typedFieldInput(ctx, c.base, string(v.AppendValueText(nil)), 0); err != nil {
			return err
		}
	}
	row := Row{v}
	applyEnumColumns(row, c.enum)
	for _, ck := range c.checks {
		ok, err := evalExpr(ck.expr, row, ctx)
		if err != nil {
			return err
		}
		if !ok.IsNull() && !(ok.Kind == KindBool && ok.BoolValue()) {
			return (&ExecError{
				Code:    "23514",
				Message: fmt.Sprintf("value for domain %s violates check constraint %q", formatTypeWithTypmod(ctx, c.domain.OID, -1), ck.name),
			}).aboutDomain(ctx, c.domain, ck.name)
		}
	}
	return nil
}

// domainOfType returns the checker of a type that is a domain. A built-in type
// costs no catalog lookup.
func domainOfType(ctx *Context, name string) (*domainChecker, error) {
	if ctx == nil || ctx.Catalog == nil || name == "" || name == "text" ||
		catalog.TypeNameToOID(name) != catalog.OIDText || name == "text" || strings.HasSuffix(name, "[]") {
		return nil, nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, nil
	}
	return domainCheckerFor(ctx, im, name)
}

// coerce is coerce_to_domain (parse_coerce.c): the coercion x to the domain's
// base type with its typmod, then the constraints.
func (c *domainChecker) coerce(ctx *Context, v Datum, x *optimizer.CastExpr) (Datum, error) {
	// Input to the base type first and then the length coercion, as PostgreSQL
	// does it: an explicit cast of a too long literal truncates.
	cast := *x
	cast.TargetType, cast.Typmod = c.base.Name, 0
	if len(c.base.Args) > 0 && bpcharCatalogType(c.base) {
		cast.TargetType = "bpchar" // char alone is char(1); the length follows
	}
	if c.base.IsArray {
		cast.TargetType += "[]"
	}
	out, err := evalCastValue(ctx, &cast, v)
	if err != nil {
		return Datum{}, err
	}
	if len(c.base.Args) > 0 && !out.IsNull() {
		if out, err = c.applyLength(ctx, &cast, out, x.Explicit); err != nil {
			return Datum{}, err
		}
	}
	return out, c.check(ctx, out)
}

// applyLength is coerce_type_typmod for the typmod of the base type.
func (c *domainChecker) applyLength(ctx *Context, cast *optimizer.CastExpr, v Datum, explicit bool) (Datum, error) {
	elem := c.base
	elem.IsArray = false
	cast.TargetType = strings.TrimSuffix(cast.TargetType, "[]")
	if cast.Typmod = optimizer.EncodeCastTypmod(elem.Name, elem.Args); len(elem.Args) == 1 &&
		(strings.EqualFold(elem.Name, "numeric") || strings.EqualFold(elem.Name, "decimal")) {
		cast.Typmod = elem.Args[0] << 16 // numeric(p) has scale 0
	}
	cast.SourceType, cast.Explicit = elem.Name, true
	length := func(v Datum) (Datum, error) {
		if !explicit && v.Kind == KindString {
			// The implicit length coercion refuses what the explicit one cuts off.
			if _, err := coerceTextLikeDatum(elem, v); err != nil {
				return Datum{}, err
			}
		}
		return evalCastValue(ctx, cast, v)
	}
	if !c.base.IsArray {
		return length(v)
	}
	cast.Operand = nil // it is the array
	arr, perr := array.Parse(v.StringValue(), array.ElemDelim(elem.Name))
	if perr != nil {
		return Datum{}, arrayInputError(perr, cast.Pos())
	}
	for i := range arr.Elems {
		e := &arr.Elems[i]
		if e.Null {
			continue
		}
		d, err := typedFieldInput(ctx, catalog.Type{Name: cast.TargetType}, e.Text, cast.Pos())
		if err == nil {
			d, err = length(d)
		}
		if err != nil {
			return Datum{}, err
		}
		e.Text = fieldText(ctx, elem, d)
	}
	return NewStringDatum(arr.Text(array.ElemDelim(elem.Name))), nil
}

// usesDomain reports whether values of type t are subject to constraints: t is
// a domain, or a domain is the type of an element or a field of it.
func usesDomain(ctx *Context, t catalog.Type) (bool, error) { return usesDomainDepth(ctx, t, 0) }

func usesDomainDepth(ctx *Context, t catalog.Type, depth int) (bool, error) {
	name := strings.TrimSuffix(t.Name, "[]")
	if ctx == nil || catalog.TypeNameToOID(name) != catalog.OIDText || name == "text" || name == "record" || depth > 16 {
		return false, nil
	}
	if c, err := domainOfType(ctx, name); c != nil || err != nil {
		return c != nil, err
	}
	fields, _ := compositeCastTarget(ctx, name)
	for _, f := range fields {
		if uses, err := usesDomainDepth(ctx, f.Type, depth+1); uses || err != nil {
			return uses, err
		}
	}
	return false, nil
}

// coerceDomains converts v to a type that usesDomain, applying the constraints
// at every level. It reports false, and returns v, for any other type.
func coerceDomains(ctx *Context, v Datum, t catalog.Type, explicit bool, pos int) (Datum, bool, error) {
	uses, err := usesDomain(ctx, t)
	if !uses || err != nil {
		return v, uses, err
	}
	name := t.Name
	if t.IsArray && !strings.HasSuffix(name, "[]") {
		name += "[]"
	}
	out, err := evalCastValue(ctx, optimizer.NewCastExpr(pos, nil, name, explicit), v)
	return out, true, err
}

// domainColumn is a column whose values are subject to constraints of a domain:
// domain is its type, or typ has elements or fields of one.
type domainColumn struct {
	col    int
	domain *domainChecker
	typ    catalog.Type
}

// domainColumns finds them, once per statement and list of columns.
func domainColumns(ctx *Context, cols []catalog.Column) ([]domainColumn, error) {
	if len(cols) == 0 {
		return nil, nil
	}
	key := columnList{&cols[0], len(cols)}
	if d, ok := ctx.domainColumns[key]; ok {
		return d, nil
	}
	var out []domainColumn
	for i := range cols {
		typ := columnDeclaredType(ctx, cols[i])
		uses, err := usesDomain(ctx, typ)
		if err != nil {
			return nil, err
		}
		if !uses || cols[i].Dropped {
			continue
		}
		dc := domainColumn{col: i, typ: typ}
		if !typ.IsArray {
			if dc.domain, err = domainOfType(ctx, typ.Name); err != nil {
				return nil, err
			}
			if dc.domain != nil && !dc.domain.notNull && !dc.domain.parts && len(dc.domain.checks) == 0 {
				continue
			}
		}
		out = append(out, dc)
	}
	if ctx.domainColumns == nil {
		ctx.domainColumns = map[columnList][]domainColumn{}
	}
	ctx.domainColumns[key] = out
	return out, nil
}

// columnDeclaredType is the type a column was declared with: Column.Type has
// the type below a domain.
func columnDeclaredType(ctx *Context, c catalog.Column) catalog.Type {
	if c.DeclaredTypeName == "" || ctx == nil {
		return c.Type
	}
	t := catalog.Type{Name: strings.TrimSuffix(c.DeclaredTypeName, "[]"), IsArray: c.Type.IsArray}
	if im, ok := underlyingInMemory(ctx.Catalog); ok && t.IsArray {
		if d, ok := im.LookupDomain(t.Name, ctx.CurrentDatabaseOid); ok {
			t.IsArray = im.IsArrayOfDomain(c.Type, d, ctx.CurrentDatabaseOid)
		}
	}
	return t
}

// forgetDomains drops what the statement compiled, after DDL on a type.
func forgetDomains(ctx *Context) {
	clear(ctx.domainCheckers)
	clear(ctx.domainColumns)
	clear(ctx.tableChecks)
}

// declaredFieldType is the type of a field of a composite type. A domain keeps
// its schema: several may have the name.
func declaredFieldType(ctx *Context, f catalog.CompositeField) catalog.Type {
	base, args, isArray := splitCompositeFieldType(f.ColType)
	if ctx != nil && strings.Contains(base, ".") {
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			if _, ok := im.LookupDomain(base, ctx.CurrentDatabaseOid); ok {
				return catalog.Type{Name: base, IsArray: isArray}
			}
		}
	}
	return catalog.Type{Name: compositeFieldBaseTypeName(base), Args: args, IsArray: isArray}
}

// validateDomainCheck is validateDomainCheckConstraint: the rows that exist
// must satisfy the new constraint.
func (o *ddlOp) validateDomainCheck(cat *catalog.InMemory, name, check string, dbOid uint32) error {
	base, ok := cat.DomainBaseType(name, dbOid)
	if !ok {
		return nil
	}
	// Its constants are evaluated even if there are no rows.
	e, err := compileDomainCheck(o.ctx, base, check)
	if err == nil {
		e, err = optimizer.FoldConstantsIn(ctxPlanCatalog(o.ctx), e)
	}
	if err != nil {
		return withoutPosition(err)
	}
	return o.scanDomainColumns(cat, name, dbOid, func(v Datum) (bool, error) {
		res, err := evalExpr(e, Row{v}, o.ctx)
		return err == nil && (res.IsNull() || res.Kind == KindBool && res.BoolValue()), err
	}, "23514", "column %q of table %q contains values that violate the new constraint")
}

// validateDomainNotNull is validateDomainNotNullConstraint.
func (o *ddlOp) validateDomainNotNull(cat *catalog.InMemory, name string, dbOid uint32) error {
	return o.scanDomainColumns(cat, name, dbOid, func(v Datum) (bool, error) { return !v.IsNull(), nil },
		"23502", "column %q of table %q contains null values")
}

func (o *ddlOp) scanDomainColumns(cat *catalog.InMemory, name string, dbOid uint32, holds func(Datum) (bool, error), code, message string) error {
	columns, container := cat.ColumnsOfDomain(name, dbOid)
	if container != nil {
		if d, ok := cat.LookupDomain(name, dbOid); ok {
			name = formatTypeWithTypmod(o.ctx, d.OID, -1)
		}
		return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot alter type \"%s\" because column \"%s.%s\" uses it",
			name, container.Table.Name, container.Table.Columns[container.Column].Name)}
	}
	if o.ctx.Pool == nil {
		return nil
	}
	for len(columns) > 0 {
		tbl, n := columns[0].Table, 1
		for n < len(columns) && columns[n].Table == tbl {
			n++
		}
		of := columns[:n]
		columns = columns[n:]
		if err := o.ctx.acquireRelLockHeld(cat.RelFileNode(tbl), lmgr.ShareLock); err != nil {
			return err
		}
		err := scanForRewrite(o.ctx, cat.RelFileNode(tbl), tbl.Columns, func(row Row) (err error) {
			if needsDetoast(row) {
				if row, err = DetoastRow(o.ctx, cat.RelFileNode(tbl), tbl.Columns, row); err != nil {
					return err
				}
			}
			for _, c := range of {
				ok, err := holds(row[c.Column])
				if err != nil {
					return err
				}
				if !ok {
					return (&ExecError{Code: code, Message: fmt.Sprintf(message, tbl.Columns[c.Column].Name, tbl.Name)}).aboutColumn(tbl, tbl.Columns[c.Column].Name)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// validateDomainConstraint is AlterDomainValidateConstraint. The catalog does
// not record that a constraint is not validated, so it always scans.
func (o *ddlOp) validateDomainConstraint(cat *catalog.InMemory, name string, s *parser.AlterDomainStmt, dbOid uint32) error {
	d, ok := cat.LookupDomain(name, dbOid)
	if !ok {
		return &ExecError{Code: "42704", Pos: s.Pos(), Message: fmt.Sprintf("type %q does not exist", s.Name)}
	}
	for _, ck := range d.Checks {
		if ck.Name == s.ConstraintName {
			return o.validateDomainCheck(cat, name, ck.Expr, dbOid)
		}
	}
	return &ExecError{Code: "42704", Message: fmt.Sprintf("constraint %q of domain %q does not exist", s.ConstraintName, s.Name)}
}
