package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// print_function_sqlbody (ruleutils.c): pg_get_functiondef prints the body of
// a SQL-standard function — RETURN expr or BEGIN ATOMIC … END — by deparsing
// the analyzed tree, with the function's parameters printed by name
// (get_parameter). goopg keeps the body's text, so it analyzes it again with
// the view analyzer, the parameters standing for names no relation column
// takes. A body the analyzer cannot print (an INSERT, a positional $n) keeps
// the stored text. M0150-0140.

// viewParam is one input parameter of the function whose body is printed.
type viewParam struct {
	name   string
	typ    uint32
	typmod int32
}

// sqlBodyParams lists r's input parameters (get_func_arg_info's IN, INOUT
// and VARIADIC arguments), in the order of their Param ids.
func sqlBodyParams(ctx *Context, r *catalog.Routine) []viewParam {
	funcs := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
	var out []viewParam
	for i, t := range r.ArgTypes {
		if i < len(r.ArgModes) && (r.ArgModes[i] == "o" || r.ArgModes[i] == "t") {
			continue
		}
		name := ""
		if i < len(r.ArgNames) {
			name = r.ArgNames[i]
		}
		out = append(out, viewParam{name: name, typ: funcs.TypeOID(t), typmod: -1})
	}
	return out
}

// deparseSQLBody is print_function_sqlbody: "RETURN …" or "BEGIN ATOMIC\n …;\nEND".
func deparseSQLBody(ctx *Context, r *catalog.Routine) (string, bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || r == nil || !r.BeginAtomic && !r.IsReturnForm {
		return "", false
	}
	params := sqlBodyParams(ctx, r)
	for _, p := range params {
		if p.typ == 0 {
			return "", false
		}
	}
	stmts, err := parser.Parse(r.Body)
	if err != nil || len(stmts) == 0 {
		return "", false
	}
	analyze := func(s parser.Stmt) (*viewQuery, *exprPrinter, bool) {
		sel, ok := s.(*parser.SelectStmt)
		if !ok {
			return nil, nil, false
		}
		env := &viewEnv{ctx: ctx, cat: im, db: catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), visible: relationVisibleFunc(ctx, im),
			params: params, funcName: r.Name}
		q, err := analyzeView(env, sel)
		if err != nil {
			return nil, nil, false
		}
		return q, &exprPrinter{ctx: ctx, funcs: env.funcs}, true
	}
	if r.IsReturnForm {
		if len(stmts) != 1 {
			return "", false
		}
		q, p, ok := analyze(stmts[0])
		if !ok || len(q.targets) != 1 || len(q.rtes) != 0 {
			return "", false
		}
		// get_query_def with no pretty flags: a subquery prints on one line.
		p.flat = true
		p.printed = printedQuery{q: q, prefix: true}
		p.add("RETURN ")
		p.topExpr(q.targets[0].node, false)
		return string(p.buf), true
	}
	var b strings.Builder
	b.WriteString("BEGIN ATOMIC\n")
	for _, s := range stmts {
		q, p, ok := analyze(s)
		if !ok {
			return "", false
		}
		// get_query_def with PRETTYFLAG_INDENT, startIndent 1, and the column
		// names not visible.
		p.indent = 1
		p.viewQuery(q, nil, false)
		b.Write(p.buf)
		b.WriteString(";\n")
	}
	b.WriteString("END")
	return b.String(), true
}
