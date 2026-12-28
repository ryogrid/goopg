package optimizer

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// planCopy maps a parser.CopyStmt to a planner.Copy node.
//
// Table-form COPY (`COPY t [(cols)] {FROM|TO} ...`) resolves the
// table and column ordinals against the catalog; the analyzer's
// InsertStmt-style checks aren't reused because COPY's column list
// can also appear on the TO side, where it picks output columns.
//
// Query-form COPY (`COPY (SELECT ...) TO STDOUT`) plans the inner
// SELECT through the regular path so the executor can drive the
// resulting Project node — the wire layer's row formatter takes
// over from there. Query-form is only valid with TO; the parser
// already enforces that.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): the inner
// SELECT allocates from it. (The QueryDML arm below plans through the
// top-level Plan entry, which mints its own scope — still globally
// unique within that plan tree.)
//
// EX3-03 cut 1: the inner SELECT prices under the statement's settings.
func planCopy(s *parser.CopyStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	if s.Query != nil {
		// PostgreSQL's grammar accepts `SELECT … INTO …` inside
		// COPY (...) but DoCopy rejects it (copyto.c: CreateTableAsStmt
		// utility) with ERRCODE_FEATURE_NOT_SUPPORTED. Mirror that — the
		// parser flags the form and stops before resolving the target.
		// M0097-0024 (copyselect).
		if s.SelectInto {
			return nil, &PlanError{
				Pos:     s.Pos(),
				Code:    "0A000",
				Message: "COPY (SELECT INTO) is not supported",
			}
		}
		// Plan the inner SELECT just like a top-level one. The
		// resulting Node tree's Output() schema is what the wire
		// layer uses for the CopyOutResponse column list.
		// A-01(ii) cut 2: shares the statement scope.
		inner, err := planSelectWithSettings(s.Query, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		return &Copy{
			pos:       s.Pos(),
			Direction: CopyTo,
			Query:     inner,
			Endpoint:  toPlannerEndpoint(s.Endpoint),
			Filename:  s.Filename,
			Options:   s.Options,
			schema:    inner.Output(),
		}, nil
	}

	if s.QueryDML != nil {
		// COPY (INSERT/UPDATE/DELETE … RETURNING) TO. Plan the
		// data-modifying statement through the normal entry point so
		// it runs (and commits, in the wire layer's COPY transaction);
		// the RETURNING rows are what gets streamed out. PostgreSQL
		// requires the RETURNING clause — without it there are no rows
		// to copy. EX3-03 cut 1: under ps, like any other DML path.
		inner, err := PlanWithSettings(s.QueryDML, cat, ps)
		if err != nil {
			return nil, err
		}
		schema := returningSchemaOf(inner)
		if schema == nil {
			// If the target table has rules registered, return a rule-specific
			// error matching PostgreSQL's DoCopy rule checks. M0097-0140.
			if msg := copyDMLRuleError(s.QueryDML, cat); msg != "" {
				return nil, &PlanError{
					Pos:     s.Pos(),
					Code:    "0A000",
					Message: msg,
				}
			}
			return nil, &PlanError{
				Pos:     s.Pos(),
				Code:    "0A000",
				Message: "COPY query must have a RETURNING clause",
			}
		}
		return &Copy{
			pos:       s.Pos(),
			Direction: CopyTo,
			Query:     inner,
			Endpoint:  toPlannerEndpoint(s.Endpoint),
			Filename:  s.Filename,
			Options:   s.Options,
			schema:    schema,
		}, nil
	}

	tbl, ok := cat.LookupTable(s.Table)
	if !ok {
		return nil, &PlanError{
			Pos:     s.Pos(),
			Code:    "42P01",
			Message: fmt.Sprintf("relation %q does not exist", s.Table),
		}
	}

	// Reject COPY TO of a plain view, which has no heap to stream from
	// (42809). COPY FROM comes to it last, see below. Materialised views are exempt —
	// they store rows in the heap like a table. The `COPY (SELECT ...)`
	// query form (handled above) is the supported way to dump a view.
	// M0097-0009 (copyselect).
	if tbl.View != nil && !tbl.IsMatView {
		if s.Direction == parser.CopyTo {
			return nil, &PlanError{
				Pos:     s.Pos(),
				Code:    "42809",
				Message: fmt.Sprintf("cannot copy from view %q", tbl.Name),
				Hint:    "Try the COPY (SELECT ...) TO variant.",
			}
		}
	}

	if tbl.PartitionMethod != "" && s.Direction == parser.CopyTo {
		return nil, &PlanError{Code: "42809", Message: fmt.Sprintf("cannot copy from partitioned table \"%s\"", tbl.Name),
			Hint: "Try the COPY (SELECT ...) TO variant."}
	}

	if tbl.ForeignServerName != "" {
		if s.Direction == parser.CopyTo {
			return nil, &PlanError{Code: "42809", Message: fmt.Sprintf("cannot copy from foreign table \"%s\"", tbl.Name),
				Hint: "Try the COPY (SELECT ...) TO variant."}
		}
		// With FREEZE the executor refuses it first.
		if err := RequireForeignRoutine(cat, tbl); err != nil && !CopyFreeze(s.Options) {
			return nil, err
		}
	}

	// Resolve the column list. An empty list means "all declared
	// columns in declared order" — same as INSERT.
	var colIndex []int
	if len(s.Columns) == 0 {
		colIndex = make([]int, 0, len(tbl.Columns))
		for i, c := range tbl.Columns {
			if c.GeneratedExpr != "" || c.Dropped { // CopyGetAttnums
				continue
			}
			colIndex = append(colIndex, i)
		}
	} else {
		colIndex = make([]int, 0, len(s.Columns))
		seen := make(map[int]struct{}, len(s.Columns))
		for _, name := range s.Columns {
			col, ok := cat.LookupColumn(tbl, name)
			if !ok {
				return nil, &PlanError{
					Pos:     s.Pos(),
					Code:    "42703",
					Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name),
				}
			}
			if col.GeneratedExpr != "" {
				return nil, &PlanError{Pos: s.Pos(), Code: "42P10",
					Message: fmt.Sprintf("column \"%s\" is a generated column", col.Name),
					Detail:  "Generated columns cannot be used in COPY."}
			}
			if _, dup := seen[col.Ordinal]; dup {
				return nil, &PlanError{
					Pos:     s.Pos(),
					Code:    "42701",
					Message: fmt.Sprintf("column %q specified more than once", name),
				}
			}
			seen[col.Ordinal] = struct{}{}
			colIndex = append(colIndex, col.Ordinal)
		}
	}

	if err := validateCopyOptions(s); err != nil {
		return nil, err
	}
	if err := checkForcedColumns(s, tbl, cat, colIndex); err != nil {
		return nil, err
	}

	where, volatile, err := copyWhere(s.Where, tbl, cat)
	if err != nil {
		return nil, err
	}

	// CopyFrom refuses the kind of the relation when BeginCopyFrom has checked the rest
	// and has asked for the data.
	if s.Direction != parser.CopyTo {
		refused := PlanError{Code: "42809", AfterCopyIn: true}
		switch {
		case tbl.IsMatView:
			refused.Message = fmt.Sprintf("cannot copy to materialized view \"%s\"", tbl.Name)
			return nil, &refused
		case tbl.View != nil && !hasInsteadOf(tbl, viewCmdInsert):
			refused.Message = fmt.Sprintf("cannot copy to view \"%s\"", tbl.Name)
			refused.Hint = "To enable copying to a view, provide an INSTEAD OF INSERT trigger."
			return nil, &refused
		}
	}

	dir := CopyFrom
	if s.Direction == parser.CopyTo {
		dir = CopyTo
	}

	schema := make(Schema, len(colIndex))
	for i, ord := range colIndex {
		col := tbl.Columns[ord]
		schema[i] = SchemaColumn{Name: col.Name, Type: col.Type}
	}

	return &Copy{
		pos:           s.Pos(),
		Direction:     dir,
		Table:         tbl,
		ColumnIndex:   colIndex,
		Endpoint:      toPlannerEndpoint(s.Endpoint),
		Filename:      s.Filename,
		Options:       s.Options,
		Where:         where,
		WhereVolatile: volatile,
		schema:        schema,
	}, nil
}

// copyWhere resolves the WHERE of COPY FROM: EXPR_KIND_COPY_WHERE and what
// DoCopy checks.
func copyWhere(e parser.Expr, tbl *catalog.Table, cat catalog.Catalog) (Expr, bool, error) {
	if e == nil {
		return nil, false, nil
	}
	var refused *PlanError
	refuse := func(x parser.Expr, code, message string) bool {
		refused = &PlanError{Code: code, Pos: x.Pos(), Message: message}
		return true
	}
	generated := ""
	parserExprHasNode(reflect.ValueOf(&e), 0, func(x any) bool {
		switch x := x.(type) {
		case *parser.SelectStmt:
			return refuse(e, "0A000", "cannot use subquery in COPY FROM WHERE condition")
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			return refuse(x.(parser.Expr), "0A000", "cannot use subquery in COPY FROM WHERE condition")
		case *parser.GroupingCall:
			return refuse(x, "42803", "grouping operations are not allowed in COPY FROM WHERE conditions")
		case *parser.FuncCall:
			switch {
			case x.Over != nil:
				return refuse(x, "42P20", "window functions are not allowed in COPY FROM WHERE conditions")
			case isAggCall(x, cat):
				return refuse(x, "42803", "aggregate functions are not allowed in COPY FROM WHERE conditions")
			case analyzer.IsSRFCall(x, cat):
				return refuse(x, "0A000", "set-returning functions are not allowed in COPY FROM WHERE conditions")
			}
		case *parser.ColumnRef:
			_, isColumn := cat.LookupColumn(tbl, x.Column)
			for _, c := range tbl.Columns {
				if c.GeneratedExpr != "" && generated == "" &&
					(c.Name == x.Column || !isColumn && x.Column == tbl.Name) {
					generated = c.Name
				}
			}
		}
		return false
	})
	if refused != nil {
		return nil, false, refused
	}
	where, err := ResolveExprOver(e, cat, "WHERE", []*catalog.Table{tbl}, []string{""})
	if err != nil {
		return nil, false, err
	}
	if generated != "" {
		return nil, false, &PlanError{Code: "42P10", Message: "generated columns are not supported in COPY FROM WHERE conditions",
			Detail: fmt.Sprintf("Column \"%s\" is a generated column.", generated)}
	}
	return where, exprListHasVolatileBuiltin([]Expr{where}, cat), nil
}

// returningSchemaOf returns the RETURNING output schema of a
// data-modifying plan node, or nil when the statement has no RETURNING
// clause. Used to gate COPY (DML) TO, which streams the RETURNING rows.
func returningSchemaOf(n Node) Schema {
	switch d := n.(type) {
	case *Insert:
		return d.ReturningSchema
	case *Update:
		return d.ReturningSchema
	case *Delete:
		return d.ReturningSchema
	case *Merge:
		return d.ReturningSchema
	}
	return nil
}

// copyDMLRuleError is what BeginCopyTo (copyto.c) says of a statement that a
// rule changes, "" without one.
func copyDMLRuleError(dml parser.Stmt, cat catalog.Catalog) string {
	var target parser.RangeVar
	var event string
	switch s := dml.(type) {
	case *parser.InsertStmt:
		target, event = s.Target, "INSERT"
	case *parser.UpdateStmt:
		target, event = s.Target, "UPDATE"
	case *parser.DeleteStmt:
		target, event = s.Target, "DELETE"
	default:
		return ""
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: target.Schema, Name: target.Name})
	if !ok || tbl == nil {
		return ""
	}
	nothing := false
	for _, r := range tbl.Rules {
		actions, _ := parser.RuleActions(r.Action)
		switch {
		case r.Event != event || r.EvEnabled() == 'D' || r.EvEnabled() == 'R':
		case len(actions) == 0:
			nothing = nothing || r.Instead && r.Qual == ""
		case !r.Instead:
			return "DO ALSO rules are not supported for COPY"
		case isNotify(actions[0]):
			return "COPY query must not be a utility command"
		case r.Qual != "":
			return "conditional DO INSTEAD rules are not supported for COPY"
		case len(actions) > 1:
			return "multi-statement DO INSTEAD rules are not supported for COPY"
		}
	}
	if nothing {
		return "DO INSTEAD NOTHING rules are not supported for COPY"
	}
	return ""
}

func isNotify(s parser.Stmt) bool {
	_, ok := s.(*parser.NotifyStmt)
	return ok
}

func toPlannerEndpoint(e parser.CopyEndpoint) CopyEndpoint {
	switch e {
	case parser.CopyEndpointStdin:
		return CopyEndpointStdin
	case parser.CopyEndpointStdout:
		return CopyEndpointStdout
	case parser.CopyEndpointFile:
		return CopyEndpointFile
	case parser.CopyEndpointProgram:
		return CopyEndpointProgram
	}
	return CopyEndpointStdin
}

// validateCopyOptions mirrors PostgreSQL's ProcessCopyOptions
// (src/backend/commands/copy.c): a per-option pass that detects
// redundant options and validates each option's value, followed by a
// pass that rejects incompatible combinations (BINARY vs DELIMITER,
// FORCE_QUOTE outside CSV / on COPY FROM, …). Both passes run at plan
// time so the wire layer rejects the command *before* entering
// copy-in mode — otherwise a bad COPY FROM STDIN would slurp the
// following statements as data and desync the rest of the batch
// (copy2 regress). Messages and check ordering are kept byte-compatible
// with PG; only the SQLSTATE codes are carried for unit tests since
// psql does not print them in the regress diff. M0097-0024.
//
// Anything semantically deeper (FORCE_QUOTE references columns that
// aren't in the column list, encoding-name validity, …) is the
// executor's problem; pinning those needs the row formatter context.
func validateCopyOptions(s *parser.CopyStmt) error {
	isFrom := s.Direction != parser.CopyTo

	var (
		formatSpecified                                        bool
		csvMode, binary                                        bool
		haveDelim, haveNull, haveQuote, haveEscape, haveHeader bool
		haveEncoding, haveConvertSel                           bool
		haveForceQuote, haveForceNotNull, haveForceNull        bool
		freezeSpecified, freezeVal                             bool
		onErrorSpecified, onErrorIsStop                        bool
		logVerbositySpecified                                  bool
		rejectLimitSpecified                                   bool
		haveDefault                                            bool
		defaultVal, delimVal, quoteVal, nullVal, escapeVal     string
	)

	conflict := func(o parser.CopyOption) error {
		// PG errorConflictingDefElem — caret on the redundant option.
		return &PlanError{Pos: o.Pos(), Code: "42601", Message: "conflicting or redundant options"}
	}

	for _, o := range s.Options {
		name := strings.ToLower(o.Name)
		switch name {
		case "format":
			if formatSpecified {
				return conflict(o)
			}
			formatSpecified = true
			switch strings.ToLower(o.Value) {
			case "text":
			case "csv":
				csvMode = true
			case "binary":
				binary = true
			case "":
				return &PlanError{Pos: o.Pos(), Code: "42601", Message: "FORMAT requires a value"}
			default:
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("COPY format \"%s\" not recognized", o.Value)}
			}
		case "csv":
			// Legacy bareword trail (pre-9.0 syntax, `COPY ... CSV`).
			// PG's grammar folds this into the same "format" DefElem as
			// `WITH (FORMAT csv)` (gram.y copy_opt_item: BINARY/CSV both
			// produce makeDefElem("format", ...)), so a real duplicate
			// (legacy CSV + legacy CSV, or legacy CSV + FORMAT csv/binary)
			// is caught by the same formatSpecified guard.
			if formatSpecified {
				return conflict(o)
			}
			formatSpecified = true
			csvMode = true
		case "binary":
			// Legacy bareword trail (`COPY ... BINARY`) — see "csv" above.
			if formatSpecified {
				return conflict(o)
			}
			formatSpecified = true
			binary = true
		case "freeze":
			if freezeSpecified {
				return conflict(o)
			}
			freezeSpecified = true
			freezeVal = o.Bool || copyOptionBoolValue(o.Value)
		case "delimiter":
			if haveDelim {
				return conflict(o)
			}
			haveDelim = true
			delimVal = o.Value
		case "null":
			if haveNull {
				return conflict(o)
			}
			haveNull = true
			nullVal = o.Value
		case "default":
			// PG 16+ DEFAULT 'string' (copy.c ProcessCopyOptions): a field
			// equal to it takes the column's default. M0095-0004c2.
			if haveDefault {
				return conflict(o)
			}
			haveDefault = true
			defaultVal = o.Value
		case "header":
			if haveHeader {
				return conflict(o)
			}
			haveHeader = true
			if o.Value != "" {
				switch strings.ToLower(o.Value) {
				case "true", "false", "on", "off", "0", "1", "match":
				default:
					return &PlanError{Pos: o.Pos(), Code: "22023", Message: "header requires a Boolean value or \"match\""}
				}
			}
		case "quote":
			if haveQuote {
				return conflict(o)
			}
			haveQuote = true
			quoteVal = o.Value
		case "escape":
			if haveEscape {
				return conflict(o)
			}
			haveEscape = true
			escapeVal = o.Value
		case "force_quote":
			if haveForceQuote {
				return conflict(o)
			}
			haveForceQuote = true
			if !o.Star && len(o.Cols) == 0 {
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("argument to option \"%s\" must be a list of column names", name)}
			}
		case "force_not_null":
			if haveForceNotNull {
				return conflict(o)
			}
			haveForceNotNull = true
			if !o.Star && len(o.Cols) == 0 {
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("argument to option \"%s\" must be a list of column names", name)}
			}
		case "force_null":
			if haveForceNull {
				return conflict(o)
			}
			haveForceNull = true
			if !o.Star && len(o.Cols) == 0 {
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("argument to option \"%s\" must be a list of column names", name)}
			}
		case "convert_selectively":
			if haveConvertSel {
				return conflict(o)
			}
			haveConvertSel = true
		case "encoding":
			if haveEncoding {
				return conflict(o)
			}
			haveEncoding = true
		case "on_error":
			if onErrorSpecified {
				return conflict(o)
			}
			onErrorSpecified = true
			// PG defGetCopyOnErrorChoice: direction check precedes value.
			if !isFrom {
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: "COPY ON_ERROR cannot be used with COPY TO"}
			}
			switch strings.ToLower(o.Value) {
			case "stop":
				onErrorIsStop = true
			case "ignore":
			default:
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("COPY ON_ERROR \"%s\" not recognized", o.Value)}
			}
		case "log_verbosity":
			if logVerbositySpecified {
				return conflict(o)
			}
			logVerbositySpecified = true
			switch strings.ToLower(o.Value) {
			case "silent", "default", "verbose":
			default:
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("COPY LOG_VERBOSITY \"%s\" not recognized", o.Value)}
			}
		case "reject_limit":
			if rejectLimitSpecified {
				return conflict(o)
			}
			rejectLimitSpecified = true
			n, err := strconv.ParseInt(strings.TrimSpace(o.Value), 10, 64)
			if o.Value == "" || err != nil {
				return &PlanError{Pos: o.Pos(), Code: "42601", Message: fmt.Sprintf("%s requires a numeric value", name)}
			}
			if n <= 0 {
				return &PlanError{Pos: o.Pos(), Code: "22023", Message: fmt.Sprintf("REJECT_LIMIT (%d) must be greater than zero", n)}
			}
		default:
			return &PlanError{Pos: o.Pos(), Code: "42601", Message: fmt.Sprintf("option \"%s\" not recognized", name)}
		}
	}

	// Incompatible-combination pass — PG ProcessCopyOptions ordering.
	if binary && haveDelim {
		return &PlanError{Pos: s.Pos(), Code: "42601", Message: "cannot specify DELIMITER in BINARY mode"}
	}
	if binary && haveNull {
		return &PlanError{Pos: s.Pos(), Code: "42601", Message: "cannot specify NULL in BINARY mode"}
	}
	if binary && haveDefault {
		return &PlanError{Pos: s.Pos(), Code: "42601", Message: "cannot specify DEFAULT in BINARY mode"}
	}
	if haveDefault && strings.ContainsAny(defaultVal, "\r\n") {
		return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY default representation cannot use newline or carriage return"}
	}
	if !binary {
		given := func(have bool, value *string) *string {
			if have {
				return value
			}
			return nil
		}
		if err := checkCopyCharacters(csvMode, given(haveDelim, &delimVal), given(haveNull, &nullVal), given(haveQuote, &quoteVal), given(haveEscape, &escapeVal)); err != nil {
			return err
		}
	}
	if binary && haveHeader {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "cannot specify HEADER in BINARY mode"}
	}
	if !csvMode && haveQuote {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY QUOTE requires CSV mode"}
	}
	if !csvMode && haveEscape {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY ESCAPE requires CSV mode"}
	}
	if !csvMode && haveForceQuote {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY FORCE_QUOTE requires CSV mode"}
	}
	if haveForceQuote && isFrom {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY FORCE_QUOTE cannot be used with COPY FROM"}
	}
	if !csvMode && haveForceNotNull {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY FORCE_NOT_NULL requires CSV mode"}
	}
	if haveForceNotNull && !isFrom {
		return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY FORCE_NOT_NULL cannot be used with COPY TO"}
	}
	if !csvMode && haveForceNull {
		return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY FORCE_NULL requires CSV mode"}
	}
	if haveForceNull && !isFrom {
		return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY FORCE_NULL cannot be used with COPY TO"}
	}
	if !binary {
		delim, null, quote := "\t", `\N`, ""
		if csvMode {
			delim, null, quote = ",", "", `"`
		}
		if haveDelim {
			delim = delimVal
		}
		if haveNull {
			null = nullVal
		}
		if haveQuote {
			quote = quoteVal
		}
		if strings.Contains(null, delim) {
			return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY delimiter character must not appear in the NULL specification"}
		}
		if csvMode && strings.Contains(null, quote) {
			return &PlanError{Pos: s.Pos(), Code: "22023", Message: "CSV quote character must not appear in the NULL specification"}
		}
	}
	if freezeVal && !isFrom {
		return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY FREEZE cannot be used with COPY TO"}
	}
	if haveDefault {
		// copy.c's DEFAULT block, against the effective delimiter, quote and
		// NULL string (their CSV / TEXT defaults when not given).
		if !isFrom {
			return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY DEFAULT cannot be used with COPY TO"}
		}
		delim, null := "\t", `\N`
		if csvMode {
			delim, null = ",", ""
		}
		if haveDelim {
			delim = delimVal
		}
		if haveNull {
			null = nullVal
		}
		quote := `"`
		if haveQuote {
			quote = quoteVal
		}
		if delim != "" && strings.Contains(defaultVal, delim[:1]) {
			return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "COPY delimiter character must not appear in the DEFAULT specification"}
		}
		if csvMode && quote != "" && strings.Contains(defaultVal, quote[:1]) {
			return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "CSV quote character must not appear in the DEFAULT specification"}
		}
		if null == defaultVal {
			return &PlanError{Pos: s.Pos(), Code: "0A000", Message: "NULL specification and DEFAULT specification cannot be the same"}
		}
	}
	if binary && onErrorSpecified && !onErrorIsStop {
		return &PlanError{Pos: s.Pos(), Code: "42601", Message: "only ON_ERROR STOP is allowed in BINARY mode"}
	}
	// PG tests `opts_out->reject_limit && !opts_out->on_error` where
	// COPY_ON_ERROR_STOP is the zero value (postgres/src/include/commands/
	// copy.h:39), so an EXPLICIT `ON_ERROR stop` is rejected exactly like an
	// omitted ON_ERROR — only IGNORE licenses REJECT_LIMIT. Testing
	// !onErrorSpecified alone let `(ON_ERROR stop, REJECT_LIMIT 5)` through,
	// where the limit is then silently ignored. (review/260831-2 OP1-1)
	if rejectLimitSpecified && (!onErrorSpecified || onErrorIsStop) {
		return &PlanError{Pos: s.Pos(), Code: "22023", Message: "COPY REJECT_LIMIT requires ON_ERROR to be set to IGNORE"}
	}
	return nil
}

// CopyFreeze is true if the options turn FREEZE on.
func CopyFreeze(options []parser.CopyOption) bool {
	return slices.ContainsFunc(options, func(o parser.CopyOption) bool {
		return strings.EqualFold(o.Name, "freeze") && (o.Bool || copyOptionBoolValue(o.Value))
	})
}

// checkForcedColumns is the check of the lists of FORCE_QUOTE, FORCE_NOT_NULL and
// FORCE_NULL in BeginCopyTo and BeginCopyFrom.
func checkForcedColumns(s *parser.CopyStmt, tbl *catalog.Table, cat catalog.Catalog, columns []int) error {
	for _, option := range []string{"force_quote", "force_not_null", "force_null"} {
		for _, o := range s.Options {
			if !strings.EqualFold(o.Name, option) {
				continue
			}
			for _, name := range o.Cols {
				col, ok := cat.LookupColumn(tbl, name)
				if !ok {
					return &PlanError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", name, tbl.Name)}
				}
				if !slices.Contains(columns, col.Ordinal) {
					return &PlanError{Code: "42P10", Message: fmt.Sprintf("%s column \"%s\" not referenced by COPY", strings.ToUpper(option), name)}
				}
			}
		}
	}
	return nil
}

// checkCopyCharacters has the checks of ProcessCopyOptions for the delimiter, the
// quote and the escape character, which are not nil if given.
func checkCopyCharacters(csv bool, delim, null, quote, escape *string) error {
	d := "\t"
	if csv {
		d = ","
	}
	if delim != nil {
		d = *delim
	}
	switch {
	case len(d) != 1:
		return &PlanError{Code: "0A000", Message: "COPY delimiter must be a single one-byte character"}
	case strings.ContainsAny(d, "\r\n"):
		return &PlanError{Code: "22023", Message: "COPY delimiter cannot be newline or carriage return"}
	case null != nil && strings.ContainsAny(*null, "\r\n"):
		return &PlanError{Code: "22023", Message: "COPY null representation cannot use newline or carriage return"}
	case !csv && strings.Contains("\\.abcdefghijklmnopqrstuvwxyz0123456789", d):
		return &PlanError{Code: "22023", Message: fmt.Sprintf("COPY delimiter cannot be \"%s\"", d)}
	case !csv:
		return nil
	}
	q := `"`
	if quote != nil {
		q = *quote
	}
	switch {
	case len(q) != 1:
		return &PlanError{Code: "0A000", Message: "COPY quote must be a single one-byte character"}
	case d == q:
		return &PlanError{Code: "22023", Message: "COPY delimiter and quote must be different"}
	case escape != nil && len(*escape) != 1:
		return &PlanError{Code: "0A000", Message: "COPY escape must be a single one-byte character"}
	}
	return nil
}

// copyOptionBoolValue interprets a COPY flag option's textual value as a
// boolean (PG defGetBoolean). A bare flag is handled by the caller via
// CopyOption.Bool; this covers the explicit `freeze off` / `freeze on`
// forms.
func copyOptionBoolValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "yes", "1":
		return true
	default:
		return false
	}
}
