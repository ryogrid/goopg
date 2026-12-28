package executor

// operators_ddl_partition.go — partition key and bound validation.
// Called from execCreateTable and execCreatePartitionChild BEFORE CreateTable
// to prevent cascade "already exists" errors. M0097-0023.

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// ──────────────────────────────────────────────────────────────────────────────
// DEFAULT expression validation
// ──────────────────────────────────────────────────────────────────────────────

// validateDefaultExpr checks that a column DEFAULT expression is valid:
// no column references, aggregates, subqueries, or SRFs.
//
// M0134-0016b: each error stamps the position of the offending sub-node
// (v.Pos()) rather than the caller-supplied `pos` (the statement's own
// position, always 0 within a single-statement text and therefore the
// "unset" sentinel — see ExecError.Pos doc). `pos` is retained only as the
// value forwarded through pure structural recursion (BinaryOp, CastExpr,
// …) that never itself raises an error. Mirrors PG's per-node `location`
// threaded into parser_errposition (postgres/src/backend/parser/
// parse_expr.c:585-601).
func validateDefaultExpr(e parser.Expr, pos int, ctx *Context) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *parser.ColumnRef:
		return &ExecError{Code: "0A000", Pos: v.Pos(),
			Message: "cannot use column reference in DEFAULT expression"}
	case *parser.FuncCall:
		name := strings.ToLower(v.Name.Name)
		// Check args first (column refs inside aggregates are still column refs).
		for _, arg := range v.Args {
			if err := validateDefaultExpr(arg, pos, ctx); err != nil {
				return err
			}
		}
		if v.Over != nil {
			return &ExecError{Code: "42P20", Pos: v.Pos(),
				Message: "window functions are not allowed in DEFAULT expressions"}
		}
		if isKnownAggregate(name) || isUserDefinedAggregate(name, ctx) {
			return &ExecError{Code: "42803", Pos: v.Pos(),
				Message: "aggregate functions are not allowed in DEFAULT expressions"}
		}
		if isBuiltinSRF(name) {
			return &ExecError{Code: "0A000", Pos: v.Pos(),
				Message: "set-returning functions are not allowed in DEFAULT expressions"}
		}
		// Check catalog for user-defined SRFs.
		if rs := routineRegistry(ctx); rs != nil {
			// bindDefault refuses the others.
			if rs := rs.LookupByName(v.Name); len(rs) > 0 && !slices.ContainsFunc(rs, func(r *catalog.Routine) bool { return !r.ReturnsSet }) {
				return &ExecError{Code: "0A000", Pos: v.Pos(),
					Message: "set-returning functions are not allowed in DEFAULT expressions"}
			}
		}
	case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
		// All three carry a nested SELECT in expression position.
		return &ExecError{Code: "0A000", Pos: v.Pos(),
			Message: "cannot use subquery in DEFAULT expression"}
	case *parser.BinaryOp:
		if err := validateDefaultExpr(v.Left, pos, ctx); err != nil {
			return err
		}
		return validateDefaultExpr(v.Right, pos, ctx)
	case *parser.UnaryOp:
		return validateDefaultExpr(v.Operand, pos, ctx)
	case *parser.CastExpr:
		return validateDefaultExpr(v.Operand, pos, ctx)
	case *parser.CollateExpr:
		if pos > 0 {
			pos = v.Pos()
		}
		if _, err := collationOID(ctx, pos, v.CollationRef()); err != nil {
			return err
		}
		return validateDefaultExpr(v.Operand, pos, ctx)
	case *parser.ArrayConstructorExpr:
		// ARRAY[e1, e2, …]
		for _, el := range v.Elements {
			if err := validateDefaultExpr(el, pos, ctx); err != nil {
				return err
			}
		}
	case *parser.RowExpr:
		// (e1, e2, …) row/tuple constructor
		for _, el := range v.Elems {
			if err := validateDefaultExpr(el, pos, ctx); err != nil {
				return err
			}
		}
	case *parser.CaseExpr:
		// CASE [operand] WHEN cond THEN result … [ELSE result] END
		if err := validateDefaultExpr(v.Operand, pos, ctx); err != nil {
			return err
		}
		for _, w := range v.Whens {
			if err := validateDefaultExpr(w.When, pos, ctx); err != nil {
				return err
			}
			if err := validateDefaultExpr(w.Then, pos, ctx); err != nil {
				return err
			}
		}
		return validateDefaultExpr(v.Else, pos, ctx)
	case *parser.InExpr:
		// `x IN (subquery)` is a subquery; `x IN (val_list)` recurses into
		// the operand and each list element.
		if v.Subquery != nil {
			return &ExecError{Code: "0A000", Pos: pos,
				Message: "cannot use subquery in DEFAULT expression"}
		}
		if err := validateDefaultExpr(v.Operand, pos, ctx); err != nil {
			return err
		}
		for _, el := range v.List {
			if err := validateDefaultExpr(el, pos, ctx); err != nil {
				return err
			}
		}
	case *parser.IsNullExpr:
		return validateDefaultExpr(v.Operand, pos, ctx)
	case *parser.IsBoolExpr:
		return validateDefaultExpr(v.Operand, pos, ctx)
	case *parser.IsDistinctFromExpr:
		if err := validateDefaultExpr(v.Left, pos, ctx); err != nil {
			return err
		}
		return validateDefaultExpr(v.Right, pos, ctx)
	case *parser.ArraySubscriptExpr:
		if err := validateDefaultExpr(v.Base, pos, ctx); err != nil {
			return err
		}
		if err := validateDefaultExpr(v.Index, pos, ctx); err != nil {
			return err
		}
		return validateDefaultExpr(v.Upper, pos, ctx)
	case *parser.ExtractExpr:
		return validateDefaultExpr(v.Source, pos, ctx)
	}
	return nil
}

// ──────────────────────────────────────────────────────────────────────────────
// Partition KEY validation (PARTITION BY clause)
// ──────────────────────────────────────────────────────────────────────────────

// validatePartitionKey validates the PARTITION BY clause of a CREATE TABLE.
// Must be called before CreateTable to prevent cascade "already exists" errors.
func validatePartitionKey(s *parser.CreateTableStmt, cols []catalog.Column, ctx *Context) error {
	pb := s.PartitionBy
	if pb == nil {
		return nil
	}
	pos := s.Pos()

	method := strings.ToLower(pb.Method)
	switch method {
	case "list", "range", "hash":
	default:
		// M0134-0016b: caret on the method token ("MAGIC" in `PARTITION BY
		// MAGIC (a)`), not the statement start — matches PG's
		// parser_errposition(@2) on the partition strategy token
		// (postgres/src/backend/commands/tablecmds.c: transformPartitionSpec).
		return &ExecError{Code: "22023", Pos: pb.MethodPos,
			Message: fmt.Sprintf("unrecognized partitioning strategy %q", method)}
	}

	nKeyCols := len(pb.KeyCols)

	// "(column)" and "(x COLLATE y)" are the same as without the parentheses.
	for i, e := range pb.KeyExprs {
		c, ok := e.(*parser.CollateExpr)
		if ok && sliceItem(pb.Collations, i) == "" {
			pb.Collations = append(append([]string(nil), pb.Collations...), make([]string, nKeyCols-len(pb.Collations))...)
			pb.Collations[i] = c.CollationName
		}
		if ok {
			e = c.Operand
		}
		ref, ok := e.(*parser.ColumnRef)
		if ok && ref.Schema == "" && (ref.Table == "" || ref.Table == s.Name.Name) && slices.ContainsFunc(cols, func(c catalog.Column) bool { return c.Name == ref.Column }) {
			pb.KeyCols[i], e = ref.Column, nil
		}
		pb.KeyExprs[i] = e
	}

	// LIST can have only 1 key column.
	if method == "list" && nKeyCols > 1 {
		return &ExecError{Code: "42P17", Pos: pos,
			Message: `cannot use "list" partition strategy with more than one column`}
	}

	// Build column lookup map.
	colsByName := make(map[string]catalog.Column, len(cols))
	for _, c := range cols {
		colsByName[c.Name] = c
	}

	// System-column name set: single source of truth is isSystemColumn in
	// operators_ddl.go (M0134-0002 C8). The partition-key check case-folds
	// first (the parser has already folded unquoted identifiers; `lower` keeps
	// the pre-existing behavior for quoted mixed-case names unchanged).
	for i := 0; i < nKeyCols; i++ {
		colName := pb.KeyCols[i]
		// M0134-0016b: the column-reference token's own position, captured by
		// the parser at parsePartitionKeyCols time (KeyColPos[i]); 0 (no
		// caret) for expression keys, matching the colName=="" branch below.
		colPos := 0
		if i < len(pb.KeyColPos) {
			colPos = pb.KeyColPos[i]
		}

		if colName == "" {
			// Expression key.
			if i < len(pb.KeyExprs) && pb.KeyExprs[i] != nil {
				for _, c := range cols {
					if c.GeneratedAlways && anyColumnRef(reflect.ValueOf(pb.KeyExprs[i]), func(r *parser.ColumnRef) bool { return r.Column == c.Name }) {
						return generatedPartitionKeyError(c.Name, 0)
					}
				}
				if err := validatePartKeyExpr(pb.KeyExprs[i], pos, i+1, ctx); err != nil {
					return err
				}
				_, err := optimizer.ResolveExprOver(pb.KeyExprs[i], ctxPlanCatalog(ctx), "", []*catalog.Table{{Name: s.Name.Name, Columns: cols}}, []string{""})
				if xe, ok := planErrorAsExec(err).(*ExecError); ok {
					xe.Pos = 0 // transformPartitionSpec has no source text
					return xe
				}
			}
			continue
		}

		lower := colName

		// System column check.
		if isSystemColumn(lower) {
			return &ExecError{Code: "42P17", Pos: colPos,
				Message: fmt.Sprintf("cannot use system column %q in partition key", lower)}
		}

		// Column existence check.
		col, found := colsByName[lower]
		if !found {
			return &ExecError{Code: "42703", Pos: colPos,
				Message: fmt.Sprintf("column %q named in partition key does not exist", colName)}
		}

		if col.GeneratedAlways {
			return generatedPartitionKeyError(col.Name, colPos)
		}
	}
	return checkPartitionKeyTypes(ctx, pb, s.Name.Name, cols, s.Pos())
}

func generatedPartitionKeyError(col string, pos int) error {
	return &ExecError{Code: "42P17", Pos: pos, Message: "cannot use generated column in partition key",
		Detail: fmt.Sprintf("Column \"%s\" is a generated column.", col)}
}

// checkPartitionKeyTypes is the end of ComputePartitionAttrs (tablecmds.c): the
// collation and the operator class of each key column.
func checkPartitionKeyTypes(ctx *Context, pb *parser.PartitionByClause, name string, cols []catalog.Column, pos int) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	if err := bindPartitionKey(ctx, pb, name, cols); err != nil {
		return err
	}
	tbl := &catalog.Table{Columns: cols, DBOid: ctx.CurrentDatabaseOid, PartitionMethod: strings.ToUpper(pb.Method),
		PartitionKey: pb.KeyCols, PartitionKeyExprs: pb.KeyExprs}
	am, method, missing := "btree", uint32(403), isBtreeUnsupportedType
	if tbl.PartitionMethod == "HASH" {
		am, method, missing = "hash", 405, isHashUnsupportedType
	}
	key, err := partitionKeyColumns(im, tbl)
	if err != nil {
		return err
	}
	for i := range key.Cols {
		t, err := partitionKeyTypeOf(im, tbl, key, i)
		if err != nil {
			return err
		}
		typ := key.Cols[i].Type
		if name := sliceItem(pb.Collations, i); name != "" {
			if _, err := collationOID(ctx, 0, parser.ObjectName{Schema: sliceItem(pb.CollationSchemas, i), Name: name}); err != nil {
				return err
			}
			if t.typeCollation == 0 {
				return &ExecError{Code: "42804", Message: "collations are not supported by type " + formatTypeWithTypmod(ctx, t.oid, -1)}
			}
		}
		class := sliceItem(pb.OpClasses, i)
		if class == "" {
			if !typ.IsArray && missing(typ.Name) {
				return &ExecError{Code: "42704", Message: fmt.Sprintf("data type %s has no default operator class for access method \"%s\"", formatTypeWithTypmod(ctx, t.oid, -1), am),
					Hint: fmt.Sprintf("You must specify a %s operator class or define a default %s operator class for the data type.", am, am)}
			}
			continue
		}
		class = class[strings.LastIndexByte(class, '.')+1:]
		known, accepts := partitionOpclassAccepts(im, class, method, t, typ.IsArray)
		if !known {
			return &ExecError{Code: "42704", Message: fmt.Sprintf("operator class \"%s\" does not exist for access method \"%s\"", class, am)}
		}
		if !accepts {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("operator class \"%s\" does not accept data type %s", class, formatTypeWithTypmod(ctx, t.oid, -1))}
		}
	}
	return nil
}

func sliceItem(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return ""
}

// validatePartKeyExpr validates an expression used as a partition key.
// keyColNum is 1-based for error messages.
func validatePartKeyExpr(e parser.Expr, pos int, keyColNum int, ctx *Context) error {
	if err := validatePartKeyExprInner(e, pos, keyColNum, ctx, false); err != nil {
		return err
	}
	if !anyColumnRef(reflect.ValueOf(e), func(*parser.ColumnRef) bool { return true }) {
		if x, err := optimizer.ResolveExprOver(e, ctxPlanCatalog(ctx), "", nil, nil); err == nil && optimizer.SetCall(x, ctxPlanCatalog(ctx)) != nil {
			return &ExecError{Code: "0A000", Message: "set-returning functions are not allowed in partition key expressions"}
		}
		return &ExecError{Code: "42P17", Pos: pos, Message: "cannot use constant expression as partition key"}
	}
	return nil
}

// validatePartKeyExprInner is the recursive worker. nested=true means we are
// inside a compound expression (BinaryOp, FuncCall arg, etc.) where bare
// integer/boolean/null constants are valid operands, not top-level keys.
func validatePartKeyExprInner(e parser.Expr, pos int, keyColNum int, ctx *Context, nested bool) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *parser.IntegerConst, *parser.NumericConst, *parser.BooleanConst, *parser.NullConst:
		if !nested {
			return &ExecError{Code: "42P17", Pos: pos,
				Message: "cannot use constant expression as partition key"}
		}
		return nil
	case *parser.StringConst:
		if !nested {
			// Bare string literal has pseudo-type unknown.
			return &ExecError{Code: "42P16", Pos: pos,
				Message: fmt.Sprintf("partition key column %d has pseudo-type unknown", keyColNum)}
		}
		return nil
	case *parser.RowExpr:
		return &ExecError{Code: "42P16", Pos: pos,
			Message: fmt.Sprintf("partition key column %d has pseudo-type record", keyColNum)}
	case *parser.FuncCall:
		if v.Over != nil {
			return &ExecError{Code: "42P20", Pos: pos,
				Message: "window functions are not allowed in partition key expressions"}
		}
		name := strings.ToLower(v.Name.Name)
		if isKnownAggregate(name) || isUserDefinedAggregate(name, ctx) {
			return &ExecError{Code: "42803", Pos: pos,
				Message: "aggregate functions are not allowed in partition key expressions"}
		}
		// Check catalog for SRF or non-immutable.
		var routines []*catalog.Routine
		if rs := routineRegistry(ctx); rs != nil {
			routines = calledRoutines(ctx, v)
			// bindPartitionKey refuses the others.
			if len(routines) > 0 && !slices.ContainsFunc(routines, func(r *catalog.Routine) bool { return !r.ReturnsSet }) {
				return &ExecError{Code: "0A000", Pos: pos,
					Message: "set-returning functions are not allowed in partition key expressions"}
			}
		}
		// The volatility test itself is ComputePartitionAttrs' half of the same
		// upstream predicate CheckPredicate/ComputeIndexAttrs use for indexes
		// (contain_mutable_functions), so both goopg ports now share one
		// classifier — see index_mutability.go. This site used to consult ONLY
		// routineRegistry(ctx), i.e. user-defined functions, so a bare volatile
		// BUILT-IN (`PARTITION BY RANGE ((a + (random()*10)::int))`) was accepted;
		// funcCallIsNonImmutable falls through to the pg_proc.dat-derived
		// built-in set when the name is not a user routine. M0134-0170.
		// bindPartitionKey decides between overloaded functions.
		if len(routines) < 2 && funcCallIsNonImmutable(v, ctx) {
			return &ExecError{Code: "42P17", Pos: pos,
				Message: "functions in partition key expression must be marked IMMUTABLE"}
		}
		// No-arg IMMUTABLE user function is a constant expression.
		if len(routines) > 0 && len(v.Args) == 0 {
			return &ExecError{Code: "42P17", Pos: pos,
				Message: "cannot use constant expression as partition key"}
		}
		// Recursively validate args — constants are valid as function arguments.
		for _, arg := range v.Args {
			if err := validatePartKeyExprInner(arg, pos, keyColNum, ctx, true); err != nil {
				return err
			}
		}
	case *parser.SubqueryExpr:
		return &ExecError{Code: "0A000", Pos: pos,
			Message: "cannot use subquery in partition key expression"}
	case *parser.BinaryOp:
		if err := validatePartKeyExprInner(v.Left, pos, keyColNum, ctx, true); err != nil {
			return err
		}
		return validatePartKeyExprInner(v.Right, pos, keyColNum, ctx, true)
	case *parser.UnaryOp:
		return validatePartKeyExprInner(v.Operand, pos, keyColNum, ctx, true)
	case *parser.CastExpr:
		return validatePartKeyExprInner(v.Operand, pos, keyColNum, ctx, true)
	case *parser.ColumnRef:
		if isSystemColumn(v.Column) {
			return &ExecError{Code: "42P17", Pos: pos,
				Message: "partition key expressions cannot contain system column references"}
		}
		return nil
	case *parser.IsNullExpr:
		return validatePartKeyExprInner(v.Operand, pos, keyColNum, ctx, true)
	case *parser.CollateExpr:
		return validatePartKeyExprInner(v.Operand, pos, keyColNum, ctx, true)
	}
	return nil
}

// isBtreeUnsupportedType returns true for types without a default btree opclass.
func isBtreeUnsupportedType(typeName string) bool {
	switch typeName {
	case "point", "line", "lseg", "box", "path", "polygon", "circle",
		"json", "jsonpath", "xml", "xid", "cid", "aclitem", "refcursor", "pg_snapshot", "txid_snapshot", "gtsvector":
		return true
	}
	return false
}

// isHashUnsupportedType is isBtreeUnsupportedType for hash.
func isHashUnsupportedType(typeName string) bool {
	switch typeName {
	case "xid", "cid", "aclitem":
		return false
	case "money", "bit", "varbit", "bit varying", "tsvector", "tsquery":
		return true
	}
	return isBtreeUnsupportedType(typeName)
}

// ──────────────────────────────────────────────────────────────────────────────
// Partition BOUND validation (FOR VALUES clause)
// ──────────────────────────────────────────────────────────────────────────────

// validatePartBoundExpr checks that a single partition bound expression is valid:
// no column references, aggregates, subqueries, or SRFs.
func validatePartBoundExpr(e parser.Expr, pos int, parent *catalog.Table) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *parser.ColumnRef:
		return &ExecError{Code: "0A000", Pos: v.Pos(),
			Message: "cannot use column reference in partition bound expression"}
	case *parser.FuncCall:
		name := strings.ToLower(v.Name.Name)
		if isKnownAggregate(name) {
			// PG checks args for column refs before reporting aggregate error;
			// recursing through validatePartBoundExpr (rather than the old
			// containsColumnRef bool probe) also carries the column ref's own
			// position (M0134-0016b), e.g. the caret on "a" in `sum(a)`.
			for _, arg := range v.Args {
				if err := validatePartBoundExpr(arg, pos, parent); err != nil {
					return err
				}
			}
			return &ExecError{Code: "42803", Pos: v.Pos(),
				Message: "aggregate functions are not allowed in partition bound"}
		}
		if isBuiltinSRF(name) {
			return &ExecError{Code: "0A000", Pos: v.Pos(),
				Message: "set-returning functions are not allowed in partition bound"}
		}
		for _, arg := range v.Args {
			if err := validatePartBoundExpr(arg, pos, parent); err != nil {
				return err
			}
		}
	case *parser.SubqueryExpr:
		return &ExecError{Code: "0A000", Pos: v.Pos(),
			Message: "cannot use subquery in partition bound"}
	case *parser.CollateExpr:
		if partKeyHasIntegerType(parent) {
			return &ExecError{Code: "42P18", Pos: v.Pos(),
				Message: fmt.Sprintf("collations are not supported by type %s", partKeyFirstTypeName(parent))}
		}
		return validatePartBoundExpr(v.Operand, pos, parent)
	case *parser.BinaryOp:
		if err := validatePartBoundExpr(v.Left, pos, parent); err != nil {
			return err
		}
		return validatePartBoundExpr(v.Right, pos, parent)
	case *parser.UnaryOp:
		return validatePartBoundExpr(v.Operand, pos, parent)
	case *parser.CastExpr:
		return validatePartBoundExpr(v.Operand, pos, parent)
	case *parser.InExpr:
		for _, arg := range v.List {
			if err := validatePartBoundExpr(arg, pos, parent); err != nil {
				return err
			}
		}
	}
	return nil
}

// partKeyHasIntegerType returns true if the parent's first partition key column is integer.
func partKeyHasIntegerType(parent *catalog.Table) bool {
	if len(parent.PartitionKey) == 0 {
		return false
	}
	keyCol := parent.PartitionKey[0]
	for _, col := range parent.Columns {
		if col.Name == keyCol {
			switch col.Type.Name {
			case "int", "int2", "int4", "int8", "integer", "bigint", "smallint":
				return true
			}
		}
	}
	return false
}

// partKeyFirstTypeName returns the display type name of the first partition key column.
func partKeyFirstTypeName(parent *catalog.Table) string {
	if len(parent.PartitionKey) == 0 {
		return "unknown"
	}
	keyCol := parent.PartitionKey[0]
	for _, col := range parent.Columns {
		if col.Name == keyCol {
			switch col.Type.Name {
			case "int", "int4":
				return "integer"
			case "int2":
				return "smallint"
			case "int8":
				return "bigint"
			case "float4":
				return "real"
			case "float8":
				return "double precision"
			}
			return col.Type.Name
		}
	}
	return "unknown"
}

// ──────────────────────────────────────────────────────────────────────────────
// Shared helpers
// ──────────────────────────────────────────────────────────────────────────────

// isKnownAggregate returns true if name is a known SQL aggregate function name.
func isKnownAggregate(name string) bool {
	switch name {
	case "sum", "avg", "count", "min", "max", "array_agg", "string_agg",
		"bool_and", "bool_or", "every", "bit_and", "bit_or", "xmlagg",
		"corr", "covar_pop", "covar_samp", "regr_avgx", "regr_avgy",
		"regr_count", "regr_intercept", "regr_r2", "regr_slope",
		"regr_sxx", "regr_sxy", "regr_syy", "stddev", "stddev_pop",
		"stddev_samp", "variance", "var_pop", "var_samp",
		"any_value", "bit_xor", "range_agg", "range_intersect_agg":
		return true
	}
	_, ok := optimizer.JSONAggregate(name)
	return ok
}

// isUserDefinedAggregate checks catalog for a user-defined aggregate with this name.
func isUserDefinedAggregate(name string, ctx *Context) bool {
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		return len(im.UserAggregatesNamed(parser.ObjectName{Name: name}, ctx.CurrentDatabaseOid)) > 0
	}
	return false
}

// isBuiltinSRF returns true for well-known built-in set-returning functions.
func isBuiltinSRF(name string) bool {
	switch name {
	case "generate_series", "generate_subscripts", "unnest",
		"json_each", "json_each_text", "json_array_elements",
		"jsonb_each", "jsonb_each_text", "jsonb_array_elements",
		"string_to_table", "regexp_split_to_table":
		return true
	}
	return false
}

// funcExprContainsName returns true if expr (a partition-key expression) contains
// a FuncCall whose Name.Name matches funcName (case-insensitive). Used to detect
// partition-key dependencies when dropping a function.
func funcExprContainsName(expr parser.Expr, funcName string) bool {
	if expr == nil {
		return false
	}
	switch v := expr.(type) {
	case *parser.FuncCall:
		if strings.EqualFold(v.Name.Name, funcName) {
			return true
		}
		for _, arg := range v.Args {
			if funcExprContainsName(arg, funcName) {
				return true
			}
		}
	case *parser.BinaryOp:
		return funcExprContainsName(v.Left, funcName) || funcExprContainsName(v.Right, funcName)
	case *parser.UnaryOp:
		return funcExprContainsName(v.Operand, funcName)
	case *parser.CastExpr:
		return funcExprContainsName(v.Operand, funcName)
	}
	return false
}

// partitionKeyExprUsesColumn returns true if expr (a partition-key expression)
// references a column whose name matches colLower (already lower-cased)
// case-insensitively. It is the structural replacement for the old
// `strings.Contains(fmt.Sprintf("%v", expr), colLower)` heuristic, whose Go
// `%v` rendering embeds raw pointer addresses and could false-positive on the
// target column name via ASLR hex digits (flipping the DROP COLUMN partition-key
// guard silent<->error between runs). Matches by column name only (ignore .Table/.Schema
// qualification) — the same convention as the plain-key loop and
// evalPartitionKeyExpr (operators_storage.go). PG's equivalent is
// has_partition_attrs (postgres/src/backend/catalog/partition.c:255):
// expression key via pull_varattnos (optimizer/util/var.c:296) + bms_overlap.
func partitionKeyExprUsesColumn(e parser.Expr, colLower string) bool {
	return anyColumnRef(reflect.ValueOf(e), func(c *parser.ColumnRef) bool { return c.Column == colLower })
}

// partitionKeyUsesColumn reports whether tbl (a partitioned table) references
// colLower (already lower-cased) in its partition key — either as a bare key
// column or inside an expression key. Factored out of the DROP COLUMN / ALTER
// TYPE partition-key guards (M0134-0002 C9 residuals). PG's equivalent is
// has_partition_attrs (postgres/src/backend/catalog/partition.c:255), which
// each ALTER arm re-hits on every descendant relation when recursing.
func (o *ddlOp) partitionKeyUsesColumn(tbl *catalog.Table, colLower string) bool {
	if tbl.PartitionMethod == "" {
		return false
	}
	for _, keyCol := range tbl.PartitionKey {
		if keyCol == colLower {
			return true
		}
	}
	for _, expr := range tbl.PartitionKeyExprs {
		if partitionKeyExprUsesColumn(expr, colLower) {
			return true
		}
	}
	return false
}
