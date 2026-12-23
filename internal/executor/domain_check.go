package executor

import (
	"fmt"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// domainChecker holds the constraints of a domain and of the domains below it
// in the order PostgreSQL applies them (load_domaintype_info, typcache.c): NOT
// NULL first, then the checks, those of base domains before those of the domains
// over them and by name within one domain.
type domainChecker struct {
	domain  *catalog.Domain
	notNull bool
	checks  []compiledDomainCheck
	enum    []*catalog.EnumType // of value, nil if it is not an enum
}

type compiledDomainCheck struct {
	name string
	expr optimizer.Expr // over one column, value
}

// domainCheckerFor returns the checker of the domain name, nil if name is not a
// domain or has nothing to check. It is compiled once per statement.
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
	over := &catalog.Table{Name: "_chk", Columns: []catalog.Column{{Name: "value", Type: base}}}
	for i := len(levels) - 1; i >= 0; i-- {
		checks := append([]catalog.DomainCheck(nil), levels[i].Checks...)
		sort.SliceStable(checks, func(a, b int) bool { return checks[a].Name < checks[b].Name })
		for _, ck := range checks {
			if ck.Expr == "" {
				continue
			}
			unusable := func(err error) error {
				return &ExecError{Code: "XX000", Message: fmt.Sprintf("could not evaluate check constraint %q of domain %s: %v", ck.Name, levels[i].Name, err)}
			}
			stmts, err := parser.Parse("SELECT " + ck.Expr)
			if err != nil {
				return nil, unusable(err)
			}
			sel, ok := stmts[0].(*parser.SelectStmt)
			if !ok || len(sel.Targets) != 1 {
				return nil, unusable(fmt.Errorf("not an expression: %s", ck.Expr))
			}
			e, err := optimizer.ResolveExprOver(sel.Targets[0].Expr, ctxPlanCatalog(ctx), "", []*catalog.Table{over}, []string{""})
			if err != nil {
				return nil, unusable(err)
			}
			c.checks = append(c.checks, compiledDomainCheck{ck.Name, e})
		}
	}
	if et, ok := enumInputType(ctx, base.Name); ok && !base.IsArray {
		c.enum = []*catalog.EnumType{et}
	}
	if !c.notNull && len(c.checks) == 0 {
		return nil, nil
	}
	return c, nil
}

// checkElements checks each element of v, a value of a column of type t, which
// is an array of the domain.
func (c *domainChecker) checkElements(ctx *Context, t catalog.Type, v Datum) error {
	if v.IsNull() || strings.HasSuffix(t.Name, "[]") {
		return nil
	}
	arr, ok := parseMDArrayText(v.StringValue(), array.ElemDelim(t.Name))
	if !ok {
		return nil
	}
	t.IsArray = false
	for _, e := range arr.elems {
		d := NullDatum
		if e.Quoted || !strings.EqualFold(strings.TrimSpace(e.Text), "NULL") {
			var err error
			if d, err = typedFieldInput(ctx, t, e.Text, 0); err != nil {
				return err
			}
		}
		if err := c.check(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// check is ExecEvalConstraintNotNull and ExecEvalConstraintCheck. A NULL value
// is checked too: CHECK (VALUE IS NOT NULL) refuses it.
func (c *domainChecker) check(ctx *Context, v Datum) error {
	if c.notNull && v.IsNull() {
		return &ExecError{
			Code:    "23502",
			Message: fmt.Sprintf("domain %s does not allow null values", strings.ToLower(c.domain.Name)),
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
			return &ExecError{
				Code:    "23514",
				Message: fmt.Sprintf("value for domain %s violates check constraint %q", strings.ToLower(c.domain.Name), ck.name),
			}
		}
	}
	return nil
}
