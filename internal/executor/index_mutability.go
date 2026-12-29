package executor

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// index_mutability.go — PostgreSQL's "functions in index expression /
// index predicate must be marked IMMUTABLE" gate.
//
// Upstream sites (postgres/src/backend/commands/indexcmds.c):
//
//	CheckPredicate()      :1843-1857 — the WHERE clause of a partial index
//	ComputeIndexAttrs()   :2015-2019 — every non-Var index key expression
//
// Both raise ERRCODE_INVALID_OBJECT_DEFINITION (42P17) from
// contain_mutable_functions_after_planning(). The rule exists for a
// correctness reason, not a stylistic one: an index entry computed from a
// non-IMMUTABLE expression cannot be reproduced at probe time, so the index
// silently disagrees with the heap and the planner returns wrong answers from
// an index scan that a seq scan would have answered correctly.
//
// goopg had neither check. `CREATE INDEX ON t ((clock_timestamp()::text))`,
// `CREATE INDEX ON t (a) WHERE a > random()::int` and every user-defined
// VOLATILE/STABLE function in a key expression were accepted outright
// (verified live against PG 18.3 — 6 of 12 probe statements diverged).
// The sibling gate for partition keys DOES exist
// (validatePartKeyExprInner, operators_ddl_partition.go:283-325, PG's
// ComputePartitionAttrs), so this is the "sibling code paths must stay in
// sync" pattern: one of two ports of the same upstream predicate was
// written and the other was not. Both now share exprHasNonImmutableFunction
// below, which also fixes the partition-key path's own gap — it consulted
// ONLY routineRegistry(ctx) (user-defined functions), so a bare volatile
// BUILT-IN such as `PARTITION BY RANGE ((a + (random()*10)::int))` slipped
// through it too.
//
// M0134-0170 (sized out of sqljson_queryfuncs.sql, whose
// "Test mutabilily of query functions" block is 28 consecutive statements
// asserting exactly this error).

// exprHasNonImmutableFunction reports whether e contains a function call that
// PostgreSQL would classify as non-IMMUTABLE, i.e. whether
// contain_mutable_functions() would return true for the transformed tree.
//
// Resolution order per call, mirroring PG's name lookup:
//
//  1. a user-defined routine of that name in the catalog wins. A
//     LANGUAGE sql routine is INLINED by PG before the volatility test, so its
//     body is scanned instead of trusting its declared marker (that is why
//     `CREATE FUNCTION f() RETURNS int VOLATILE LANGUAGE sql AS 'SELECT 1'`
//     is still usable in an index expression upstream); any other language is
//     taken at its declared provolatile.
//  2. otherwise it is a built-in, classified by nonImmutableBuiltinNames —
//     see pg_nonimmutable_builtins.go for how that set is derived from
//     pg_proc.dat and why mixed-volatility names are deliberately absent.
//
// Unknown names are treated as immutable: an index expression naming a
// function that does not exist at all is a separate error PG raises earlier,
// and goopg does not raise it yet (ledger M0134-0170b).
func exprHasNonImmutableFunction(e parser.Expr, ctx *Context) bool {
	found := false
	walkParserExprFuncCalls(e, func(fc *parser.FuncCall) {
		if found {
			return
		}
		if funcCallIsNonImmutable(fc, ctx) {
			found = true
		}
	})
	return found
}

// funcCallIsNonImmutable is the per-call classification described above.
func funcCallIsNonImmutable(fc *parser.FuncCall, ctx *Context, active ...*catalog.Routine) bool {
	if routines := calledRoutines(ctx, fc); len(routines) > 0 {
		return slices.ContainsFunc(routines, func(r *catalog.Routine) bool { return routineIsMutable(r, ctx, active...) })
	}
	// A schema-qualified name is only a built-in when it is pg_catalog's.
	if fc.Name.Schema != "" && fc.Name.Schema != "pg_catalog" {
		return false
	}
	return nonImmutableBuiltinNames[strings.ToLower(fc.Name.Name)] || parser.IsNoParenFuncName(fc.Name.Name) ||
		nonImmutableBuiltinNames[fc.Name.Name]
}

// calledRoutines are the functions of users that fc can mean: the one that its stored
// name has, or those on the search path that take as many arguments.
func calledRoutines(ctx *Context, fc *parser.FuncCall) []*catalog.Routine {
	rs := routineRegistry(ctx)
	if rs == nil {
		return nil
	}
	all := rs.LookupByName(fc.Name)
	if len(all) == 0 || fc.Name.Schema != "" {
		return all
	}
	var out []*catalog.Routine
	hidden := map[string]bool{}
	for _, schema := range searchPathSchemas(ctx) {
		for _, r := range all {
			if n := r.NumInputArgs(); r.Schema != schema || hidden[r.Signature()] || len(fc.Args) > n && !slices.Contains(r.ArgModes, "v") {
				continue
			}
			hidden[r.Signature()] = true
			out = append(out, r)
		}
	}
	return out
}

// routineIsMutable reports whether a call of r is left with something that is not
// immutable after planning: r itself, or its body if inline_function takes that.
// active are the functions whose bodies are being read.
func routineIsMutable(r *catalog.Routine, ctx *Context, active ...*catalog.Routine) bool {
	if r.Volatile == "i" {
		return false // a body that is less than that is not taken
	}
	if r.Language != "sql" || r.IsProcedure || r.IsWindow || r.SecurityDefiner || r.ReturnsSet || len(r.Config) > 0 ||
		slices.Contains(active, r) {
		return true
	}
	stmts, err := parser.Parse(r.Body)
	if err != nil || len(stmts) != 1 {
		return true
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok || !isBareExpression(sel) {
		return true
	}
	types, names := routineInputParams(r)
	child := *ctx
	bindRoutineScope(&child, r, types)
	if sel, ok = bindSQLFuncParams(&child, sel, r.Name, names).(*parser.SelectStmt); !ok {
		return true
	}
	body, _ := bindTreeNames(&child, sel.Targets[0].Expr, "", exprScope{})
	mutable := false
	walkParserExprFuncCalls(body, func(fc *parser.FuncCall) {
		mutable = mutable || funcCallIsNonImmutable(fc, &child, append(active, r)...)
	})
	return mutable
}

// walkParserExprFuncCalls invokes visit for every parser.FuncCall reachable
// from e, depth-first. Unlike optimizer.walkExpr (planner.go:8105) it covers
// every parser.Expr implementation, which matters here because an index
// expression is arbitrary user SQL: CASE arms, ARRAY[…] elements, row
// constructors, subscripts, COLLATE wrappers and aggregate FILTER/ORDER BY
// tails all have to be reached or the gate is trivially bypassable
// (`CREATE INDEX ON t ((CASE WHEN true THEN random() ELSE 0 END))`).
//
// Sub-SELECTs (SubqueryExpr, ExistsExpr, ArraySubqueryExpr, InExpr's
// Subquery) are NOT descended into: PG rejects a subquery in an index
// expression or predicate much earlier, in transformExpr's EXPR_KIND_INDEX_*
// handling, so any function inside one is unreachable by this gate upstream
// too.
func walkParserExprFuncCalls(e parser.Expr, visit func(*parser.FuncCall)) {
	switch x := e.(type) {
	case nil:
		return
	case *parser.FuncCall:
		visit(x)
		for _, a := range x.Args {
			walkParserExprFuncCalls(a, visit)
		}
		walkParserExprFuncCalls(x.Filter, visit)
		for _, sb := range x.OrderBy {
			walkParserExprFuncCalls(sb.Expr, visit)
		}
		for _, sb := range x.WithinGroup {
			walkParserExprFuncCalls(sb.Expr, visit)
		}
	case *parser.BinaryOp:
		walkParserExprFuncCalls(x.Left, visit)
		walkParserExprFuncCalls(x.Right, visit)
	case *parser.UnaryOp:
		walkParserExprFuncCalls(x.Operand, visit)
	case *parser.CastExpr:
		walkParserExprFuncCalls(x.Operand, visit)
	case *parser.CollateExpr:
		walkParserExprFuncCalls(x.Operand, visit)
	case *parser.IsNullExpr:
		walkParserExprFuncCalls(x.Operand, visit)
	case *parser.IsBoolExpr:
		walkParserExprFuncCalls(x.Operand, visit)
	case *parser.IsDistinctFromExpr:
		walkParserExprFuncCalls(x.Left, visit)
		walkParserExprFuncCalls(x.Right, visit)
	case *parser.CaseExpr:
		walkParserExprFuncCalls(x.Operand, visit)
		for _, w := range x.Whens {
			walkParserExprFuncCalls(w.When, visit)
			walkParserExprFuncCalls(w.Then, visit)
		}
		walkParserExprFuncCalls(x.Else, visit)
	case *parser.RowExpr:
		for _, el := range x.Elems {
			walkParserExprFuncCalls(el, visit)
		}
	case *parser.ArrayConstructorExpr:
		for _, el := range x.Elements {
			walkParserExprFuncCalls(el, visit)
		}
	case *parser.ArraySubscriptExpr:
		walkParserExprFuncCalls(x.Base, visit)
		walkParserExprFuncCalls(x.Index, visit)
		walkParserExprFuncCalls(x.Upper, visit)
	case *parser.InExpr:
		walkParserExprFuncCalls(x.Operand, visit)
		for _, el := range x.List {
			walkParserExprFuncCalls(el, visit)
		}
	case *parser.LikeEscapePattern:
		walkParserExprFuncCalls(x.Pattern, visit)
		walkParserExprFuncCalls(x.Escape, visit)
	case *parser.ExtractExpr:
		walkParserExprFuncCalls(x.Source, visit)
	case *parser.GroupingCall:
		for _, a := range x.Args {
			walkParserExprFuncCalls(a, visit)
		}
	case *parser.IndirectionStar:
		walkParserExprFuncCalls(x.Source, visit)
	}
	// Every remaining implementation of parser.Expr is a leaf that cannot
	// contain a function call (the literal constants, ColumnRef, ParamRef,
	// StarExpr, DefaultMarker, TypedStringLit, IntervalLit,
	// PartitionRangeBoundKeyword) or a sub-SELECT wrapper, deliberately not
	// descended into per the doc comment above.
}

// boundToTable is e over tbl with the stored names of the functions that it calls.
func boundToTable(ctx *Context, e parser.Expr, tbl *catalog.Table) parser.Expr {
	bound, _ := bindTreeNames(ctx, e, "", tableScope("", tbl.Name, tbl.Columns))
	return bound
}

// checkIndexPredicateMutability is CheckPredicate (indexcmds.c:1843).
func checkIndexPredicateMutability(pred parser.Expr, tbl *catalog.Table, ctx *Context, pos int) error {
	return checkIndexMutable(ctx, pred, tbl, pos, "functions in index predicate must be marked IMMUTABLE")
}

// checkMutable raises message if contain_mutable_functions_after_planning is true for e
// over tbl. The names in e decide about what the planner does not know here.
func checkMutable(ctx *Context, e parser.Expr, tbl *catalog.Table, pos int, message string) error {
	if e == nil {
		return nil
	}
	_, err := checkPlanned(ctx, e, tbl, pos, message)
	return err
}

// checkIndexMutable is checkMutable under the search path of DefineIndex.
func checkIndexMutable(ctx *Context, e parser.Expr, tbl *catalog.Table, pos int, message string) error {
	if e == nil {
		return nil
	}
	e = boundToTable(ctx, e, tbl)
	cat := withFixedPath(storedPlanCatalog(ctx))
	restore, err := restrictSearchPath(ctx)
	if err != nil {
		return err
	}
	defer restore()
	_, err = checkBound(ctx, e, cat, tbl, pos, message)
	return err
}

func checkPlanned(ctx *Context, e parser.Expr, tbl *catalog.Table, pos int, message string) (constant bool, err error) {
	return checkBound(ctx, boundToTable(ctx, e, tbl), storedPlanCatalog(ctx), tbl, pos, message)
}

func checkBound(ctx *Context, e parser.Expr, cat catalog.Catalog, tbl *catalog.Table, pos int, message string) (constant bool, err error) {
	traits, err := optimizer.TraitsAfterPlanning(e, cat, tbl)
	if err != nil {
		return false, planErrorAsExec(err)
	}
	if traits.Mutable || !traits.Known && exprHasNonImmutableFunction(e, ctx) {
		return false, &ExecError{Code: "42P17", Pos: pos, Message: message}
	}
	return traits.Constant, nil
}

// checkIndexExprMutability is ComputeIndexAttrs' per-expression test
// (indexcmds.c:2015-2019). exprs is the ColExprs slice, whose entries are nil
// for plain column keys — those are Vars upstream and are never tested.
func checkIndexExprMutability(exprs []parser.Expr, tbl *catalog.Table, ctx *Context, pos int) error {
	for _, e := range exprs {
		if err := checkIndexMutable(ctx, e, tbl, pos, "functions in index expression must be marked IMMUTABLE"); err != nil {
			return err
		}
	}
	return nil
}

// rejectSystemColumnsInIndex is DefineIndex's check of the keys, expressions and
// predicate (indexcmds.c:1103-1150).
func rejectSystemColumnsInIndex(s *parser.CreateIndexStmt) error {
	found := slices.ContainsFunc(s.Columns, isSystemColumn) || slices.ContainsFunc(s.IncludeColumns, isSystemColumn)
	for _, e := range append(slices.Clone(s.ColExprs), s.Predicate) {
		if e != nil {
			rewriteExprValue(reflect.ValueOf(&e), func(x parser.Expr) (parser.Expr, bool) {
				ref, ok := x.(*parser.ColumnRef)
				found = found || ok && isSystemColumn(ref.Column)
				return nil, false
			}, 0)
		}
	}
	if found {
		return &ExecError{Code: "0A000", Message: "index creation on system columns is not supported"}
	}
	return nil
}
