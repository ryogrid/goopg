package parser

import (
	"errors"
	"slices"
	"strconv"
	"fmt"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/adt/similarto"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Support helpers for grammar actions (docs/design/not_ralph/
// 02-grammar-porting-guide.md §3 rule 3): anything longer than ~10 lines
// lives here instead of inline, keeping the .y diffable against upstream.

// qname is a dotted-name carrier: qualified_name builds it, consumers
// (column refs, table refs) interpret the part count. Mirrors upstream's
// {list} handling in ColId '.' attr_name chains.
type qname struct {
	parts []string
	pos   int // absolute offset of the FIRST part
}

// distinctInfo carries opt_all_distinct's result (upstream splits this into
// opt_all_clause + distinct_clause; see pg_grammar.y note).
type distinctInfo struct {
	distinct bool
	on       []Expr // DISTINCT ON list (P1.3)
}

// columnRefFromParts interprets 1..3 parts as column / table.column /
// schema.table.column (gram.y :15640 c_expr case via ColumnRef). More than
// three parts is upstream's "improper qualified name" error; we surface the
// same wording through the legacy parser at P2 when Typename rules land —
// for now a 4-part name degrades to its last three parts, which no current
// differential fixture exercises.
func columnRefFromParts(q qname) Expr {
	parts := q.parts
	if len(parts) > 3 {
		parts = parts[len(parts)-3:]
	}
	return NewColumnRef(q.pos, parts)
}

// rangeVarFromName interprets a FROM-item dotted name: last part = relation
// name, second-to-last = schema (when present). Three-plus-part names
// degrade like columnRefFromParts above.
func rangeVarFromName(q qname, alias string) RangeVar {
	schema := ""
	name := ""
	switch n := len(q.parts); {
	case n == 1:
		name = q.parts[0]
	default:
		schema = q.parts[n-2]
		name = q.parts[n-1]
	}
	return NewRangeVar(q.pos, schema, name, alias)
}

// foldNegate mirrors gram.y's doNegate (:10874): unary minus applied
// directly to a numeric literal folds INTO the constant instead of building
// a UnaryOp node.
//
// This DIVERGES from legacy, which never folds — `SELECT -1`,
// `INSERT INTO t VALUES (-1)`, `LIMIT -1` and `FOR VALUES FROM (-1)` all build
// UnaryOp{OpUnaryNeg, IntegerConst{1}} there. The divergence is deliberate and
// pre-existing: difftest_known_diffs.md rules it "(b)-inverted — yacc is RIGHT,
// made moot at cutover", pinned on both sides by TestKnownDiffUnaryMinusFold.
// b_expr's new unary-sign alternatives inherit it, which is why BETWEEN's
// signed bounds fold too; that is consistent, not a new divergence.
// foldNegate takes the MINUS sign's own offset: when the operand is not a
// literal the result is a UnaryOp, and select.go anchors that at the sign,
// not at the operand (`SELECT -f(1)` is 7, the '-', not 8).
func foldNegate(pos int, e Expr) Expr {
	switch v := e.(type) {
	case *IntegerConst:
		v.Value = -v.Value
		return v
	case *NumericConst:
		v.Value = "-" + v.Value
		return v
	default:
		return NewUnaryOp(pos, OpUnaryNeg, e)
	}
}

// selectLimit carries opt_select_limit's result (gram.y :13261 SelectLimit).
type selectLimit struct {
	count    Expr // LIMIT n / FETCH n
	offset   Expr // OFFSET n
	withTies bool        // FETCH ... WITH TIES
	tiesPos  int         // of WITH
	set      bool
}

// apply is the part of insertSelectOptions (gram.y) for LIMIT, after the sort
// and the locking clauses of m.
func (sl *selectLimit) apply(l *lexerState, m *SelectStmt) {
	if sl == nil {
		return
	}
	m.Limit, m.Offset, m.WithTies = sl.count, sl.offset, sl.withTies
	if !sl.withTies || l.err != nil {
		return
	}
	if len(m.OrderBy) == 0 {
		l.err = &SyntaxError{Message: "WITH TIES cannot be specified without ORDER BY clause", Raw: true, Pos: sl.tiesPos}
		return
	}
	for _, lock := range m.Locking {
		if lock.WaitPolicy == LockWaitSkipLocked {
			l.err = &SyntaxError{Message: "SKIP LOCKED and WITH TIES options cannot be used together", Raw: true, Pos: sl.tiesPos}
			return
		}
	}
}

// liftLimit moves the LIMIT and OFFSET of from to the query to that it is the
// last member of.
func liftLimit(to, from *SelectStmt) {
	if to.Limit == nil && from.Limit != nil {
		to.Limit, to.WithTies = from.Limit, from.WithTies
		from.Limit, from.WithTies = nil, false
	}
	if to.Offset == nil && from.Offset != nil {
		to.Offset, from.Offset = from.Offset, nil
	}
}

// gateSyntaxError records a mid-parse hard error (the LIMIT #,# shape,
// gram.y :13290-13296 raises ereport from inside an action). The parser
// keeps reducing; ParseOne surfaces the recorded error afterwards.
func gateSyntaxError(l *lexerState, msg, hint string) {
	if l.err == nil {
		l.err = &SyntaxError{Message: msg, Hint: hint, Raw: true, Pos: l.lastConsumedPos()}
	}
}

// joinSpec carries the join-type prefix of a JOIN clause (NATURAL? LEFT?
// CROSS? ...) before the right-hand table ref.
type joinSpec struct {
	jt      JoinType
	natural bool
	pos     int // byte offset of the LAST keyword of the join prefix
}

// newJoinSpec maps the grammar's spelling to JoinType + natural flag,
// mirroring parseJoinClause's switch (select.go:1276-1313).
func newJoinSpec(natural bool, kind string) *joinSpec {
	jt := JoinInner
	switch kind {
	case "left":
		jt = JoinLeft
	case "right":
		jt = JoinRight
	case "full":
		jt = JoinFull
	case "cross":
		jt = JoinCross
	}
	return &joinSpec{jt: jt, natural: natural}
}

// joinQual carries a join qualifier pair (ON expr | USING cols | neither).
type joinQual struct {
	on    Expr
	using []string
	alias string
}

// buildJoin assembles one JoinExpr and validates the qualifier combination
// like parseJoinClause (:1329-1360): NATURAL CROSS JOIN rejected.
func buildJoin(l *lexerState, spec *joinSpec, right RangeVar, q joinQual) JoinExpr {
	j := NewJoinExpr(spec.pos, spec.jt, spec.natural, right, q.on, q.using)
	j.UsingAlias = q.alias
	if spec.jt == JoinCross && spec.natural {
		l.err = &SyntaxError{Message: "NATURAL CROSS JOIN is not supported", Raw: true, Pos: spec.pos}
		return j
	}
	return j
}

// joinOperand is a FROM item as one relation: a join becomes the group that it
// is with parentheses around it.
func joinOperand(l *lexerState, fe FromExpr) RangeVar {
	if len(fe.Joins) == 0 {
		return fe.Base
	}
	return groupedJoinRangeVar(l, fe.pos, syntheticParenSelect(fe.pos, fe), "", nil, false)
}

// derivedRangeVar mirrors parseRangeVar's subquery arm (:1416-1452):
// mandatory-in-practice alias with a synthetic __sq_<pos-hex> fallback and
// the optional column-alias list.
func derivedRangeVar(l *lexerState, pos int, sub *SelectStmt, alias string, cols []string, lateral bool) RangeVar {
	if alias == "" {
		alias = "__sq_" + strconvFormatHex(pos)
	}
	// NewRangeVar seeds the unexported pos ('(' position, matching legacy);
	// Subquery/Lateral/Columns are exported and set directly.
	rv := NewRangeVar(pos, "", "", alias)
	rv.Subquery = sub
	rv.Lateral = lateral
	rv.Columns = cols
	return rv
}

func groupedJoinRangeVar(l *lexerState, pos int, sub *SelectStmt, alias string, cols []string, lateral bool) RangeVar {
	rv := derivedRangeVar(l, pos, sub, alias, cols, lateral)
	rv.groupedJoin, rv.GroupedJoinUnaliased = true, alias == ""
	return rv
}

func strconvFormatHex(v int) string {
	const digits = "0123456789abcdef"
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v&0xf]
		v >>= 4
	}
	return string(buf[i:])
}

// LATERAL presence sentinels for opt_lateral (compares against $1 == latYes
// in the derived-table action).
const (
	latNo  = 0
	latYes = 1
)

// derivedAlias carries the optional alias/column-list after a FROM
// subquery's closing paren.
type derivedAlias struct {
	alias   string
	cols    []string
	defs    []ColumnDefinition
	lateral bool
}

// funcRangeVar is a function in FROM with its alias.
func funcRangeVar(fn, alias any) RangeVar {
	ft, _ := fn.(*funcTable)
	if ft == nil {
		ft = &funcTable{ref: NewTableFuncRef(0, "__missing__", nil, false, nil)}
	}
	da, _ := alias.(*derivedAlias)
	if da == nil {
		da = &derivedAlias{}
	}
	rv := NewRangeVar(ft.ref.Pos(), ft.schema, "", da.alias)
	rv.TableFunc = ft.ref
	rv.TableFunc.ColDefs = da.defs
	rv.Lateral = da.lateral
	rv.Columns = da.cols
	return rv
}

func columnDefinition(l yyLexer, pos int, name string, typ any, typPos int) ColumnDefinition {
	tw, _ := typ.(*typeWithArgs)
	if tw == nil {
		tw = &typeWithArgs{}
	}
	return ColumnDefinition{pos: pos, Name: name, Type: colTypeOf(l, tw, typPos)}
}

// lerr records a mid-parse hard error (first wins), like gateSyntaxError.
func lerr(yylex yyLexer, msg string, pos int) {
	l := yylex.(*lexerState)
	if l.err == nil {
		l.err = &SyntaxError{Message: msg, Raw: true, Pos: pos}
	}
}

// knownSRF mirrors parseRangeVar's builtin list (select.go:1487-1497);
// builtins get lowercased canonical names, everything else passes through
// as written.
var knownSRF = map[string]bool{
	"generate_series": true, "pg_input_error_info": true, "parse_ident": true,
	"pg_get_publication_tables": true, "pg_available_wal_summaries": true, "pg_wal_summary_contents": true, "pg_get_wal_summarizer_state": true,
	"verify_heapam": true, "unnest": true, "generate_subscripts": true,
	"pg_options_to_table": true, "ts_token_type": true,
}

// funcTableName replicates legacy name normalization (:1499-1528): known
// builtins are canonicalized lowercase; other functions keep their source
// spelling; schema qualifiers are dropped either way.
func funcTableName(schema, name string) string {
	if knownSRF[strings.ToLower(name)] {
		return strings.ToLower(name)
	}
	_ = schema // qualifier discarded; dispatch is by bare name
	return name
}

// rowsFromName renders RowsFromEntry.Name the way ObjectName.String() does
// for parseRowsFrom (:5247 area): dotted when qualified.
func rowsFromName(parts []string) string {
	return strings.Join(parts, ".")
}

// syntheticParenSelect wraps a grouped FROM item into `SELECT * FROM ...`
// exactly like tryParseParenJoin (:1199-1208). Note Parenthesized stays
// FALSE there — the wrapper is structural, not user-parenthesized.
func syntheticParenSelect(pos int, fe FromExpr) *SelectStmt {
	s := NewSelectStmt(pos)
	s.Targets = []ResTarget{NewResTarget(pos, "", NewStarExpr(pos, "", ""))}
	s.From = flattenFrom(fe)
	s.FromExprs = []FromExpr{fe}
	return s
}

// flattenFrom extracts Base plus every join right side.
func flattenFrom(fe FromExpr) []RangeVar {
	out := []RangeVar{fe.Base}
	for _, j := range fe.Joins {
		out = append(out, j.Right)
	}
	return out
}

func newTableFuncRef(pos int, name string, args []Expr, ord bool, rows []RowsFromEntry) *TableFuncRef {
	return NewTableFuncRef(pos, name, args, ord, rows)
}

// WITH ORDINALITY presence sentinels (opt_with_ordinality).
const (
	ordNo  = 0
	ordYes = 1
)

// funcTable couples a TableFuncRef with its source schema qualifier so the
// consumer can populate RangeVar{Schema, Name:""} like legacy does
// (select.go:1474-1566 builds RangeVar from obj first).
type funcTable struct {
	ref    *TableFuncRef
	schema string
	name   string
}

// splitFuncName extracts (schema, name) from a dotted qualified name.
func splitFuncName(q qname) *funcTable {
	schema := ""
	if len(q.parts) >= 2 {
		schema = q.parts[len(q.parts)-2]
	}
	name := q.parts[len(q.parts)-1]
	return &funcTable{schema: schema, name: name}
}

// groupClause carries the GROUP BY result into simple_select's action.
type groupClause struct {
	list []Expr
	sets *GroupingSetsSpec
}

// groupItem is one comma-separated GROUP BY element after legacy's
// parseGroupByElems: its contribution to the FLAT GroupBy list, and its
// grouping-set alternatives (one entry for a plain expression).
type groupItem struct {
	flat      []Expr
	alts      [][]Expr
	construct bool
}

func plainGroupItem(e Expr) *groupItem {
	return &groupItem{flat: []Expr{e}, alts: [][]Expr{{e}}}
}

// groupingUnits reads a ROLLUP / CUBE / GROUPING SETS operand list the way
// parseGroupingUnitList does: a parenthesised group `(a, b)` — which the
// expression grammar hands back as a RowExpr — is ONE unit, everything else
// is a unit of one.
func groupingUnits(exprs []Expr) [][]Expr {
	var units [][]Expr
	for _, e := range exprs {
		if r, ok := e.(*RowExpr); ok {
			units = append(units, r.Elems)
		} else {
			units = append(units, []Expr{e})
		}
	}
	return units
}

func flattenUnits(units [][]Expr) []Expr {
	var out []Expr
	for _, u := range units {
		out = append(out, u...)
	}
	return out
}



func cartesianGroupingSets(components [][][]Expr) [][]Expr {
	sets := [][]Expr{{}}
	for _, alts := range components {
		next := make([][]Expr, 0, len(sets)*len(alts))
		for _, prefix := range sets {
			for _, alt := range alts {
				combined := make([]Expr, 0, len(prefix)+len(alt))
				combined = append(combined, prefix...)
				combined = append(combined, alt...)
				next = append(next, combined)
			}
		}
		sets = next
	}
	return sets
}

// buildGroupClause assembles GroupBy (the flat list, duplicates and all) and
// the expanded GroupingSets exactly as parseGroupByElems returns them; no
// construct means no GroupingSets at all.
func buildGroupClause(pos int, items []*groupItem) *groupClause {
	gc := &groupClause{}
	var comps [][][]Expr
	construct := false
	for _, it := range items {
		gc.list = append(gc.list, it.flat...)
		comps = append(comps, it.alts)
		construct = construct || it.construct
	}
	if construct {
		gc.sets = NewGroupingSetsSpec(pos, cartesianGroupingSets(comps))
	}
	return gc
}

// joinLegacyTokens is joinGeneratedExprTokens (ddl.go:4530) over the token
// stream between two absolute positions (exclusive of both): values joined
// with single spaces, string literals re-quoted, and no space before ')' ','
// '.', after '(' '.', or before a '(' that follows a name or ')'.
func joinLegacyTokens(l yyLexer, from, to int) string {
	ls, ok := l.(*lexerState)
	if !ok {
		return ""
	}
	render := func(tk Token) string {
		if tk.Kind == TokenStringLit {
			return "'" + strings.ReplaceAll(tk.Value, "'", "''") + "'"
		}
		if tk.Kind == TokenQuotedIdent {
			return sqlkeywords.QuoteIdentifier(tk.Value)
		}
		return tk.Value
	}
	var b strings.Builder
	var prev *Token
	for i := range ls.toks {
		tk := ls.toks[i]
		if tk.Pos <= from || tk.Pos >= to {
			continue
		}
		if prev == nil {
			b.WriteString(render(tk))
			prev = &ls.toks[i]
			continue
		}
		noSpace := false
		if tk.Kind == TokenSymbol {
			switch tk.Value {
			case ")", ",", ".":
				noSpace = true
			case "(":
				if prev.Kind == TokenIdent || prev.Kind == TokenQuotedIdent || (prev.Kind == TokenSymbol && prev.Value == ")") {
					noSpace = true
				}
			}
		}
		if prev.Kind == TokenSymbol && (prev.Value == "(" || prev.Value == ".") {
			noSpace = true
		}
		if !noSpace {
			b.WriteByte(' ')
		}
		b.WriteString(render(tk))
		prev = &ls.toks[i]
	}
	return b.String()
}

// substringSimilar ports buildSubstringSimilar (select.go): SUBSTRING(str
// SIMILAR pattern ESCAPE esc) with LITERAL pattern and escape is folded at
// parse time into substring(str, <POSIX regex>::text) through the shared
// similarto converter; a NULL pattern or escape folds to NULL; a non-literal
// operand is the same error legacy raises.
func substringSimilar(l yyLexer, pos int, str, pat, esc Expr) Expr {
	// A NULL subject makes the whole call NULL, before the pattern is even
	// looked at (legacy buildSubstringSimilar).
	if _, strNull, strOK := literalValue(str); strOK && strNull {
		return NewNullConst(pos)
	}
	patVal, patNull, patOK := literalValue(pat)
	escVal, escNull, escOK := literalValue(esc)
	ls, _ := l.(*lexerState)
	if !patOK || !escOK {
		if ls != nil && ls.err == nil {
			ls.err = &SyntaxError{Message: "SUBSTRING(... SIMILAR ... ESCAPE ...) with non-literal operands is not yet supported", Raw: true, Pos: pos}
		}
		return NewNullConst(pos)
	}
	if patNull || escNull {
		return NewNullConst(pos)
	}
	folded, err := foldSubstringSimilar(str, patVal, escVal, pos)
	if err != nil {
		if se, ok := err.(*SyntaxError); ok {
			raiseErr(l, se)
		} else if ls != nil && ls.err == nil {
			ls.err = &SyntaxError{Message: err.Error(), Raw: true, Pos: pos}
		}
		return NewNullConst(pos)
	}
	return folded
}

func literalValue(e Expr) (string, bool, bool) {
	switch x := e.(type) {
	case *StringConst:
		return x.Value, false, true
	case *NullConst:
		return "", true, true
	}
	return "", false, false
}


// setop machinery types live here so grammar actions stay tiny.
type opSpec struct {
	typ SetOpType
	all bool
	pos int
}

type setopPair struct {
	op    *opSpec
	right *SelectStmt
}

type setopChain struct {
	pairs []setopPair
}

// foldSetOps nests the chain right-to-left onto each left select's single
// SetOp slot, reproducing legacy's recursive parseSelect shape
// (A U B U C => A{Right:B{Right:C}}), INCLUDING the trailer lift: an inner
// RHS greedily takes its own ORDER BY/LIMIT/OFFSET (base_select), so each
// fold lifts them out to the left when present there and the RHS is not
// explicitly parenthesized (M0097-0024 / M0097-0042).
func foldSetOps(base *SelectStmt, pairs []setopPair) *SelectStmt {
	if len(pairs) == 0 {
		return base
	}
	node := pairs[len(pairs)-1].right
	for i := len(pairs) - 1; i >= 0; i-- {
		pr := pairs[i]
		if i < len(pairs)-1 {
			node = pr.right
		}
		left := base
		if i > 0 {
			left = pr.right
		}
		left.SetOp = NewSetOpClause(pr.op.pos, pr.op.typ, pr.op.all, node)
		if right := node; right != nil && !right.Parenthesized {
			if len(left.OrderBy) == 0 && len(right.OrderBy) != 0 {
				left.OrderBy = right.OrderBy
				right.OrderBy = nil
			}
			liftLimit(left, right)
		}
	}
	return base
}


// tableSelect builds the TABLE t shorthand (legacy :144-158): SELECT * FROM t.
func tableSelect(pos int, q qname) *SelectStmt {
	schema, name := "", ""
	if len(q.parts) == 1 {
		name = q.parts[0]
	} else {
		schema, name = q.parts[len(q.parts)-2], q.parts[len(q.parts)-1]
	}
	star := NewStarExpr(pos, "", "")
	rt := NewResTarget(pos, "", star) // legacy leaves ResTarget.pos zero here
	rv := NewRangeVar(q.pos, schema, name, "")
	s := NewSelectStmt(pos)
	s.Targets = []ResTarget{rt}
	fe := NewFromExpr(rv.Pos(), rv, nil)
	s.From = []RangeVar{rv}
	s.FromExprs = []FromExpr{fe}
	return s
}

// cteItem carries a built CTE through a node-typed union field.
type cteItem struct{ cte *CommonTableExpr }

// buildBetween desugars `[NOT] BETWEEN [SYMMETRIC] low AND high` exactly
// like parseBetweenTail (select.go:4134-4160):
//
//	x >= low AND x <= high
//	SYMMETRIC: (x>=low AND x<=high) OR (x>=high AND x<=low)
//	NOT: NOT(<the above>)
// buildBetween takes the BETWEEN keyword's own offset: select.go desugars the
// form into comparisons anchored there, not at the left operand.
func buildBetween(pos int, left Expr, low, high Expr, negated, symmetric bool) Expr {
	ge := func(a, b Expr) Expr {
		return NewBinaryOp(pos, OpGe, a, b)
	}
	le := func(a, b Expr) Expr {
		return NewBinaryOp(pos, OpLe, a, b)
	}
	and := func(a, b Expr) Expr {
		return NewBinaryOp(pos, OpAnd, a, b)
	}
	or := func(a, b Expr) Expr {
		return NewBinaryOp(pos, OpOr, a, b)
	}

	var tree Expr
	if symmetric {
		tree = or(and(ge(left, low), le(left, high)), and(ge(left, high), le(left, low)))
	} else {
		tree = and(ge(left, low), le(left, high))
	}
	if negated {
		return NewUnaryOp(pos, OpNot, tree)
	}
	return tree
}


// buildSimilarTo ports select.go:4031 constant folding for SIMILAR TO.
func buildSimilarTo(l yyLexer, left, pattern, escape Expr, pos int, negate bool) Expr {
	patVal, patNull, patOK := similarToLiteralValue(pattern)
	escVal, escNull, escOK := similarto.DefaultEscape, false, true
	if escape != nil {
		escVal, escNull, escOK = similarToLiteralValue(escape)
	}
	if !patOK || !escOK {
		return NewSimilarToPattern(pos, left, pattern, escape, negate)
	}
	if patNull || escNull {
		return NewNullConst(pos)
	}
	if err := similarto.ValidateEscape(escVal); err != nil {
		if ls, ok2 := l.(*lexerState); ok2 && ls.err == nil {
			ls.err = &SyntaxError{Raw: true, Code: "22025", Message: "invalid escape string", Hint: "Escape string must be empty or one character."}
		}
		return NewNullConst(pos)
	}
	converted := similarto.Convert(patVal, escVal)
	op := OpRegexMatch
	if negate {
		op = OpRegexNoMatch
	}
	return NewBinaryOp(pos, op, left, NewTypedStringLit(pos, "text", converted))
}

// binOp maps an operator spelling to its OpCode; unknown spellings raise a hard error.
func binOp(l yyLexer, s string) OpCode {
	if op := ParseBinaryOp(strings.TrimPrefix(s, "pg_catalog.")); op != OpUnknown {
		return op
	}
	if ls, ok := l.(*lexerState); ok && ls.err == nil {
		ls.err = &SyntaxError{Message: fmt.Sprintf("unsupported operator %q", s), Raw: true, Pos: ls.lastConsumedPos()}
	}
	return OpUnknown
}

// whens is a CaseWhen list carrier (union field).
type whenList struct {
	items []CaseWhen
}

// caseBody accumulates CASE WHEN clauses.
type caseBody struct {
	whens    []CaseWhen
	elseExpr Expr
}

// scalarSub is reserved for future use when internal/parser gains a
// dedicated ScalarSublink Expr node type (P2.2 remainder).

func lowerIdent(s string) string { return strings.ToLower(s) }

// intervalRangeOK mirrors legacy intervalRangeLowField: valid `<hi> TO <lo>`
// pairs for the interval typmod qualifier. The stored Unit is the LOW field.
var intervalRangeOK = map[[2]string]bool{
	{"year", "month"}: true,
	{"day", "hour"}: true, {"day", "minute"}: true, {"day", "second"}: true,
	{"hour", "minute"}: true, {"hour", "second"}: true,
	{"minute", "second"}: true,
}

// buildIntervalQualified builds the Form-1 `interval '<body>' <qualifier>`
// IntervalLit (legacy tryIntervalTypmodQualifier parity): Value keeps the raw
// body, Unit carries the low field of the range, precision clamps at 6.
func buildIntervalQualified(pos int, body, hi, lo string, prec int) Expr {
	unit := hi
	if lo != "" {
		if !intervalRangeOK[[2]string{hi, lo}] {
			unit = hi // invalid pair: caller grammar never produces one
		} else {
			unit = lo
		}
	}
	hasPrec := prec >= 0
	if !hasPrec {
		prec = 0 // legacy parity: Prec stays 0 when HasPrec is false
	} else if prec > 6 {
		prec = 6 // MAX_INTERVAL_PRECISION clamp
	}
	return NewIntervalLitQualified(pos, body, unit, hasPrec, prec)
}

// castType carries a cast-target type name through the grammar: optional
// leading schema plus the (possibly array-suffixed) type name.
// castType carries a parsed type name. args is the INLINE typmod, used only by
// the datetime targets: `time(2) with time zone` puts its precision BEFORE the
// tz mark, so col_type_name's trailing `'(' ICONST ')'` suffix cannot reach it
// and the production has to carry it itself.
type castType struct {
	schema, name string
	args         []int64
	// ivCol is the COLUMN-position typmod of an interval qualifier. The cast
	// and column paths pack the same qualifier into different numbers (see
	// IntervalQualTypmods), and cast_target cannot know which position
	// it is in, so it fills args with the cast packing — which every cast site
	// already consumes — and parks the column packing here for col_type_name.
	ivCol []int64
}

// withArrays appends n "[]" pairs the way legacy folds them into Name.
func (c castType) withArrays(n int) castType {
	for i := 0; i < n; i++ {
		c.name += "[]"
	}
	return c
}

// typmodsFor applies legacy's bare-type stamps at cast sites: bare "char"
// carries the bpchar length-1 typmod (ddl.go M0134-0070 note); everything
// else passes the grammar's typmods through untouched.
func typmodsFor(name string, given []int64, _ int) []int64 {
	// The array form `char[]` and the CHARACTER spelling are character(1) too:
	// colTypeOf stamps both after splitting the array tail off, and a cast
	// must agree (M0149-0001h1a37).
	if elem, _ := trimArrayTail(name); (elem == "char" || elem == "character") && len(given) == 0 {
		return []int64{1}
	}
	return given
}

// rejectOneByteCharTypmod raises PG's typenameTypeMod error for a type
// modifier on the one-byte "char" type: the quoted name `"char"` or any
// pg_catalog-qualified `char`, which name pg_type "char" (typmodin 0), not the
// CHAR keyword's bpchar. goopg folds both into Name "char" and tells them
// apart downstream only by a typmod, so a typmod here would silently turn the
// column or cast into bpchar(n). PG reports TypeNameToString's spelling at the
// type name (parse_type.c typenameTypeMod, ERRCODE_SYNTAX_ERROR).
// M0149-0001h1a37.
func rejectOneByteCharTypmod(l yyLexer, quoted bool, schema, name string, args []int64, pos int) {
	if len(args) == 0 || (!quoted && schema == "") {
		return
	}
	if schema != "" && schema != "pg_catalog" {
		return
	}
	if elem, _ := trimArrayTail(name); elem != "char" {
		return
	}
	shown := name
	if schema != "" {
		shown = schema + "." + name
	}
	raiseErr(l, &SyntaxError{Pos: pos, Message: fmt.Sprintf("type modifier is not allowed for type %q", shown), Raw: true})
}

// tzJoin appends the tz suffix for cast targets: "time"+"tz" -> "timetz",
// "timestamp"+"" -> "timestamp" (legacy parseMultiWordTypeName parity).
func tzJoin(base, mark string) string {
	if mark == "tz" {
		return base + "tz"
	}
	return base
}

// buildIntervalLit mirrors legacy tryTypedLiteral's embedded-string form
// (`interval '<body>'`): parse the body into interval components at AST-build
// time so the executor sees an IntervalLit datum, not text.
func buildIntervalLit(pos int, body string) Expr {
	// ORDER MATTERS, and it was wrong: legacy's parseIntervalLiteral
	// (select.go:3376) tries the Form-2 split FIRST — a plain `<N> <unit>` body
	// keeps Value/Unit and PreComputed=false — and only falls back to the
	// whole-body decode for multi-field or HH:MM:SS bodies. Going straight to
	// ParseIntervalBody made `interval '1 day'` a PreComputed literal, so every
	// routed statement using the single-unit spelling — which is exactly what
	// the TPC-H query templates use — carried a different node than legacy.
	// A body that overflows (`'2147483648 months'`) is left to interval_in
	// at run time — the cast the grammar builds for a nil result — so the
	// error quotes the whole literal as PG's does (M0149-0001h1a79a).
	if _, _, _, st := ParseIntervalBodyStatus(body, "second"); st == IntervalFieldOverflow || st == IntervalOutOfRange {
		return nil
	}
	if val, unit, ok := SplitEmbeddedInterval(body); ok {
		return NewIntervalLitEmbedded(pos, val, unit)
	}
	if SQLStandardIntervalBody(body) != body {
		return nil // depends on IntervalStyle: interval_in at run time
	}
	if m, d, us, ok := ParseIntervalBody(body); ok {
		return NewIntervalLitPre(pos, m, d, us)
	}
	// Neither form decoded: the body is not a valid interval. select.go's
	// tryTypedLiteral returns (nil,false) here, so INTERVAL is re-read as a
	// bare identifier and the literal that follows it has no production —
	// a syntax error AT THE LITERAL. Falling back to a TypedStringLit
	// accepted every malformed body instead (`interval '1days2hours'`,
	// `interval '1h2h'`, 80 executor cases).
	return nil
}

// typedLitParts splits the adapter's folded TYPEDLIT payload "type\x1fvalue"
// back into its type name and literal text.
// typedLitExpr builds the node for a TYPEDLIT terminal. The original short
// forms stay TypedStringLit; a qualified type, one with modifiers, and the
// types in castLitTypes become a cast of the string, which is what gram.y's
// makeStringConstCast builds. typePos is the type name's position, strPos the
// string's, where PG reports a bad value.
func typedLitExpr(l yyLexer, raw string, typePos, strPos int) Expr {
	spec, val := typedLitParts(raw)
	schema, name := "", spec
	var args []int64
	if open := strings.IndexByte(name, '('); open >= 0 && strings.HasSuffix(name, ")") {
		for _, a := range strings.Split(name[open+1:len(name)-1], ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
			if err != nil {
				return NewTypedStringLit(strPos, spec, val)
			}
			args = append(args, n)
		}
		name = name[:open]
	}
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		schema, name = name[:dot], name[dot+1:]
	}
	if schema == "" && args == nil && !castLitTypes[name] {
		return NewTypedStringLit(strPos, name, val)
	}
	if schema == "" && !isQuotedIdentAt(l, typePos) {
		name, args = floatNormalized(l, name, args)
	}
	if name == "character" {
		name = "bpchar"
	}
	if schema != "" && schema != "pg_catalog" && args == nil {
		// A user schema's type: typenameType checks it exists (M0149-0001h1a85).
		return newTypedLitCast(strPos, val, ObjectName{Schema: schema, Name: name}, typePos)
	}
	return NewCastExpr(strPos, NewStringConst(strPos, val), ObjectName{Schema: schema, Name: name}, args)
}

func typedLitParts(s string) (typ, val string) {
	if i := strings.IndexByte(s, 0x1f); i >= 0 {
		return s[:i], s[i+1:]
	}
	return "", s
}

// partFrameBound / partFrameExtent / partFrameExcl are grammar carriers for
// window frame clauses (support-carrier pattern: joinSpec, distinctInfo).
type partFrameBound struct {
	k   FrameBoundKind
	off Expr
}

type partFrameExtent struct {
	start      FrameBoundKind
	startOff   Expr
	end        FrameBoundKind
	endOff     Expr
	hasBetween bool
}

type partFrameExcl struct {
	x FrameExclusion
}

// finishFrame assembles the WindowFrame from the parsed parts. A single-bound
// extent (no BETWEEN) defaults EndKind to CURRENT ROW, matching gram.y.
func finishFrame(mode FrameMode, ext *partFrameExtent, ex *partFrameExcl) *WindowFrame {
	return &WindowFrame{
		Mode:       mode,
		StartKind:  ext.start,
		StartOffset: ext.startOff,
		EndKind:    ext.end,
		EndOffset:  ext.endOff,
		Exclusion:  ex.x,
		HasBetween: ext.hasBetween,
	}
}

// insSrc carries the INSERT source triple (values rows | select | defaults)
// from insert_source to insert_stmt's action (grammar carrier pattern).
type insSrc struct {
	rows [][]Expr
	sel  *SelectStmt
	def  bool
}

// updWhere carries UPDATE's WHERE tail: a plain expression or the CURRENT OF
// cursor form (mutually exclusive).
type updWhere struct {
	expr      Expr
	currentOf string
}

// colSpec carries one CREATE TABLE column definition before conversion to
// ColumnDef (grammar carrier pattern).
type colSpec struct {
	name        string
	namePos     int // ColumnDef.pos: the column NAME's offset (ddl.go parseColumnDef)
	typePos     int // ColumnType.pos: the type name's offset
	schema      string
	typ         string
	args        []int64
	isArray     bool
	constraints *colConstraints
}

// tableElem is one element of a CREATE TABLE parens list: a column spec or a
// table-level PRIMARY KEY / UNIQUE marker.
type tableElem struct {
	col        *colSpec
	keyPos     int // of a PRIMARY KEY, UNIQUE, EXCLUDE or FOREIGN KEY constraint
	pk         []string
	uq         [][]string
	check      string
	checkName  string
	fkDef      *TableForeignKeyDef
	namedPk    *TableConstraintDef
	namedUq    *TableConstraintDef
	exclusion  *TableConstraintDef
	like       *ObjectName
	likeOpts   string
	uqIncl     []string
	uqNND      bool
	uqAttrs    *constrAttrs
	pkIncl     []string
	pkAttrs    *constrAttrs
	withPairs  [][2]string
	inherits   []ObjectName
	asSelect   *SelectStmt
	partition  *PartitionByClause
	notNull    *tableNotNull
	// ofCol is a typed table's `col WITH OPTIONS ...` entry: a ColumnDef with
	// an EMPTY type, which is how legacy records it.
	ofCol      *ColumnDef
	checkNoInh bool // table-level CHECK ... NO INHERIT
	checkNotEnf bool // table-level CHECK ... NOT ENFORCED
}

// colConstraints accumulates a column's constraint suffix in CREATE TABLE.
type colConstraints struct {
	// deferrable / initiallyDeferred accumulate the ConstraintAttr items
	// (gram.y ConstraintAttr), which upstream collects as SIBLING alternatives
	// of the same col_constraint loop rather than as a trailer on each
	// constraint — that is what keeps `NOT NULL` and `NOT DEFERRABLE`
	// LALR(1)-separable. nullsNotDistinct is UNIQUE's opt_unique_null_treatment.
	deferrable        bool
	initiallyDeferred bool
	nullsNotDistinct  bool
	genExpr           string
	genAlways         bool
	genVirtual        bool
	identity          bool
	identityAlways    bool
	identitySeq       *identityOpts
	notNull    bool
	primary    bool
	unique     bool
	defExpr    Expr
	checkText  string
	checkName  string
	nnName     string
	uqName     string
	collation   string
	compression string
	nnNoInherit    bool
	checkNoInherit bool
	checkNotEnforced bool
	// nnOccur records every literal column-level NOT NULL clause in written
	// order, so resolveColumnNotNull can apply PG's conflict algorithm. A
	// single notNull flag cannot: `CONSTRAINT foo NOT NULL CONSTRAINT bar NOT
	// NULL` is a 42601 upstream and was silently collapsing to one.
	nnOccur []colNotNullOccurrence
	// fdwOptions is OPTIONS (...); sawQual notes that a ColQualList element was
	// read, after which OPTIONS is a syntax error.
	fdwOptions []FDWOptionChange
	sawQual    bool
	keyPos     int // of the first PRIMARY KEY, UNIQUE or REFERENCES
	// lastCon / sawEnforced mirror parse_utilcmd.c transformConstraintAttrs'
	// lastprimarycon and saw_enforced: an ENFORCED attribute binds to the
	// constraint element it FOLLOWS, is legal only on CHECK and FOREIGN KEY,
	// and may appear only once per element — the counter resets on each new
	// element, so `CHECK (x) NOT ENFORCED UNIQUE NOT ENFORCED` fails as
	// misplaced rather than as a duplicate.
	lastCon     string
	sawEnforced bool
	storage        string
	fk         *fkInfo
	// fkNotValid / fkNotEnforced carry `REFERENCES ... NOT VALID` and
	// `... NOT ENFORCED`. Legacy binds each attribute to the constraint it
	// FOLLOWS, so lastWasFK says which of the check/fk pair the next one hits.
	fkNotValid    bool
	fkNotEnforced bool
	lastWasFK     bool
}

// createTail accumulates trailing CREATE TABLE options (WITH/INHERITS/
// PARTITION BY/AS).
type createTail struct {
	withPairs [][2]string
	inherits  []ObjectName
	partition *PartitionByClause
	asSelect  *SelectStmt
}

// withMap folds accumulated WITH pairs into the map shape CreateTableStmt
// carries (nil when no pairs).
func (t *createTail) withMap() map[string]string {
	if len(t.withPairs) == 0 {
		return nil
	}
	m := make(map[string]string, len(t.withPairs))
	for _, pr := range t.withPairs {
		m[pr[0]] = pr[1]
	}
	return m
}


// colConstraint is one parsed column-constraint keyword group.
type colConstraint struct {
	kind string // "nn" | "pk" | "uq" | "def" | "check" | "fk" | ...
	text string          // check: raw source span; collate/compression: the name
	fk   *fkInfo         // fk: referenced table/cols + actions
	expr Expr
	seq  *identityOpts   // identity_*: the `(START WITH n ...)` option list
	name string          // `CONSTRAINT name` prefix; legacy keeps it only for NOT NULL / UNIQUE / CHECK
	notEnforced bool     // check: trailing NOT ENFORCED
	fdwOptions []FDWOptionChange
}

// identityOpts carries an identity column's sequence options — legacy's
// ColumnDef.Identity{Start,Increment,Min,Max,Cache,Cycle}. Start is a plain
// int64 (0 = unset) and the rest are pointers, exactly as the AST has them.
type identityOpts struct {
	start                 int64
	hasStart              bool
	name                  ObjectName
	logged                string
	inc, min, max, cache *int64
	cycle                 bool
}

// applyIdentityOpts copies the option list onto the column.
func applyIdentityOpts(cd *ColumnDef, o *identityOpts) {
	if o == nil {
		return
	}
	cd.IdentityStart, cd.IdentityHasStart = o.start, o.hasStart
	cd.IdentitySequence, cd.IdentityLogged = o.name, o.logged
	cd.IdentityIncrement, cd.IdentityMin, cd.IdentityMax, cd.IdentityCache = o.inc, o.min, o.max, o.cache
	cd.IdentityCycle = o.cycle
}

// tableElem is one CREATE TABLE parens element: a column or a table-level
// PRIMARY KEY / UNIQUE marker.
// typeWithArgs pairs a cast-typename with parenthesised typmod args.
type typeWithArgs struct {
	ct   castType
	args []int64
	// quoted marks a type name written as a QUOTED identifier: `"float"` names
	// a user type and must not take the float4/float8 normalisation, exactly
	// as ddl.go's `first.Kind != TokenQuotedIdent` guard has it.
	quoted bool
}

// createPrefix carries CREATE [TEMP|TEMPORARY|UNLOGGED] modifiers.
type createPrefix struct {
	temporary bool
	unlogged  bool
}

// dropBehavior maps the trailing CASCADE/RESTRICT keyword ("" = default).
func dropBehavior(s string) DropBehavior {
	if s == "cascade" {
		return DropCascade
	}
	return DropDefault
}

// objectNameFromQn converts the grammar's dotted-name carrier into an
// ObjectName (last part = name, previous = schema).
func objectNameFromQn(q qname) ObjectName {
	var o ObjectName
	o.pos = q.pos
	if n := len(q.parts); n > 0 {
		o.Name = q.parts[n-1]
		if n > 1 {
			o.Schema = q.parts[n-2]
		}
	}
	return o
}

// fkActs accumulates ON DELETE / ON UPDATE referential actions.
type fkActs struct {
	del        FKAction
	up         FKAction
	delSetCols []string // ON DELETE SET NULL|DEFAULT (cols); legacy drops the ON UPDATE form's list
}

// colConstraint kinds: "nn" | "pk" | "uq" | "def" | "check" | "fk".

// fkInfo carries a column-level FK target parsed inline.
type fkInfo struct {
	refTable   ObjectName
	refCols    []string
	onDel      FKAction
	onUp       FKAction
	delSetCols []string
	matchFull  bool
}

// namedFkAct is one ON DELETE/UPDATE referential action occurrence.
type namedFkAct struct {
	del     bool
	up      bool
	act     FKAction
	setCols []string
}

// applyFkAction folds an action occurrence into the accumulator.
func applyFkAction(a *fkActs, n *namedFkAct) *fkActs {
	if n.del {
		a.del = n.act
		a.delSetCols = n.setCols
	}
	if n.up {
		a.up = n.act
	}
	return a
}

// ctTail carries trailing CREATE TABLE options (v2 flat alternatives).
type ctTail struct {
	partOf    ObjectName
	partOfElems []*partOfElem // PARTITION OF ... ( elements )
	onCommit  string // ON COMMIT DELETE ROWS | DROP | PRESERVE ROWS
	fromVals  []Expr
	toVals    []Expr
	inVals    []Expr
	bDefault  bool
	modulus   int64
	remainder int64
	isHash    bool

	withKv    []string
	inherits  []ObjectName
	partition *PartitionByClause
	asSelect  *SelectStmt

	accessMethod string // USING am (table_access_method_clause), M0110-0001d
}

// splitKV splits a "key=value" WITH-pair string (first '=' only).
func splitKV(kv string) []string {
	return strings.SplitN(kv, "=", 2)
}

// upperIdent uppercases (PARTITION BY strategy word).
func upperIdent(s string) string { return strings.ToUpper(s) }

// txModes accumulates BEGIN/START TRANSACTION mode clauses.
type txModes struct {
	iso string
	ro  bool
	def bool
	// rwSet is true when READ ONLY or READ WRITE was given; ro then holds the
	// last one (transaction_read_only is set item by item, so the later item
	// wins). M0149-0009a.
	rwSet bool
}

// constrAttrs carries a table-level constraint's ConstraintAttributeSpec
// (gram.y): [NOT] DEFERRABLE / INITIALLY DEFERRED|IMMEDIATE. INITIALLY DEFERRED
// implies DEFERRABLE, matching legacy's parseConstraintDeferrable.
type constrAttrs struct {
	deferrable        bool
	initiallyDeferred bool
	// NOT VALID and [NOT] ENFORCED are RECORDED, not dropped: legacy keeps
	// them on TableForeignKeyDef and on a column's FK flags.
	notValid    bool
	notEnforced bool
}

// noteEnforcedAttr applies parse_utilcmd.c transformConstraintAttrs' two
// checks for a column-level [NOT] ENFORCED, IN UPSTREAM'S ORDER: misplaced
// first, then duplicate. Both are 42601 with their own wording, so they go
// through raiseErr rather than the yyLexer.Error rewriter. It returns false
// when the attribute is rejected, so the caller leaves the flags alone.
func noteEnforcedAttr(l yyLexer, cc *colConstraints, isNot bool, pos int) bool {
	switch cc.lastCon {
	case "check", "fk":
	default:
		msg := "misplaced ENFORCED clause"
		if isNot {
			msg = "misplaced NOT ENFORCED clause"
		}
		raiseErr(l, &SyntaxError{Pos: pos, Message: msg, Raw: true})
		return false
	}
	if cc.sawEnforced {
		raiseErr(l, &SyntaxError{
			Pos:     pos,
			Message: "multiple ENFORCED/NOT ENFORCED clauses not allowed",
			Raw:     true,
		})
		return false
	}
	cc.sawEnforced = true
	return true
}

// noteConstraintElem records a non-attribute constraint element as the one a
// following ENFORCED attribute binds to, resetting the per-element duplicate
// counter exactly as upstream's `default:` arm does.
func noteConstraintElem(cc *colConstraints, kind string) {
	cc.lastCon = kind
	cc.sawEnforced = false
}

func mergeConstrAttr(acc *constrAttrs, kind string) *constrAttrs {
	if acc == nil {
		acc = &constrAttrs{}
	}
	switch kind {
	case "deferrable":
		acc.deferrable = true
	case "not_deferrable":
		acc.deferrable, acc.initiallyDeferred = false, false
	case "initially_deferred":
		acc.deferrable, acc.initiallyDeferred = true, true
	case "initially_immediate":
		acc.initiallyDeferred = false
	case "not_valid":
		acc.notValid = true
	case "not_enforced":
		acc.notEnforced = true
	case "enforced":
		acc.notEnforced = false
	}
	return acc
}

// namedTableConstraint builds a CONSTRAINT-named table-level PK/UNIQUE with
// its INCLUDE list, NULLS NOT DISTINCT flag and ConstraintAttributeSpec.
func namedTableConstraint(name string, cols []string, isPrimary bool, incl []string, nnd bool, a *constrAttrs) *TableConstraintDef {
	d := NewTableConstraintDef(name, cols, isPrimary)
	d.IncludeColumns = incl
	d.NullsNotDistinct = nnd
	if a != nil {
		d.Deferrable, d.InitiallyDeferred = a.deferrable, a.initiallyDeferred
	}
	return d
}

// sessionAuthzStmt builds `SET [SESSION|LOCAL] AUTHORIZATION name|DEFAULT`.
//
// A separate `AUTHORIZATION DEFAULT` alternative would reduce/reduce against
// set_value_atom's own DEFAULT (14 conflicts), and the atom TEXT is "default"
// for both the bare keyword and the string literal 'default' — only the token
// KIND separates them, so the check is made here rather than in the grammar.
func sessionAuthzStmt(l *lexerState, local bool, atom string) Stmt {
	if l.authzIsDefaultKeyword() {
		return NewSetStmt(0, local, "session_authorization", "", true)
	}
	return NewSetStmt(0, local, "session_authorization", atom, false)
}

// authzIsDefaultKeyword reports whether the token after AUTHORIZATION is the
// bare DEFAULT keyword (not the string literal 'default').
func (l *lexerState) authzIsDefaultKeyword() bool {
	for i, t := range l.toks {
		if (t.Kind != TokenKeyword && t.Kind != TokenIdent) ||
			!strings.EqualFold(t.Value, "authorization") {
			continue
		}
		if i+1 >= len(l.toks) {
			return false
		}
		n := l.toks[i+1]
		return (n.Kind == TokenKeyword || n.Kind == TokenIdent) &&
			strings.EqualFold(n.Value, "default")
	}
	return false
}

// indexOpts carries the CREATE INDEX `WITH (...)` storage parameters that
// reach the AST. Legacy records exactly these seven and silently discards
// every other name (ddl.go:5590ff); the pointer-valued ones are three-state
// (unset / true / false) because pg_dump re-emits only what was written.
type indexOpts struct {
	fillfactor       int
	ginPendingLimit  int
	pagesPerRange    int
	buffering        string
	deduplicateItems *bool
	fastUpdate       *bool
	autoSummarize    *bool
	// names is every option name seen, verbatim and in source order — the
	// discarded ones included, so the executor can reject them the way PG's
	// parseRelOptions does. M0134-0160.
	names []string
}

// indexOptsFrom parses the `name=value` pairs str_pair_list collected. An
// unparsable value leaves the option unset, which is what legacy's guarded
// `if ok { ... }` blocks do.
func indexOptsFrom(kvs []string) *indexOpts {
	o := &indexOpts{}
	for _, kv := range kvs {
		parts := splitKV(kv)
		// Record the name before the value guard: PG's parseRelOptions validates
		// every name it is handed, including a bare `WITH (fillfactor)` (which it
		// reads as `fillfactor=true`) and anything whose value it cannot use.
		// M0134-0160.
		o.names = append(o.names, parts[0])
		if len(parts) != 2 {
			continue
		}
		name, val := strings.ToLower(parts[0]), parts[1]
		switch name {
		case "fillfactor":
			o.fillfactor = reloptInt(val)
		case "gin_pending_list_limit":
			o.ginPendingLimit = reloptInt(val)
		case "pages_per_range":
			o.pagesPerRange = reloptInt(val)
		case "buffering":
			o.buffering = strings.ToLower(val)
		case "deduplicate_items", "fastupdate", "autosummarize":
			b, ok := ParseReloptionBool(val)
			if !ok {
				continue
			}
			switch name {
			case "deduplicate_items":
				o.deduplicateItems = &b
			case "fastupdate":
				o.fastUpdate = &b
			case "autosummarize":
				o.autoSummarize = &b
			}
		}
	}
	return o
}

// reloptInt accepts only a bare run of digits, mirroring legacy's
// `if p.cur().Kind == TokenIntLit` guard: anything else leaves the option at 0.
func reloptInt(s string) int {
	if s == "" {
		return 0
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// idxTail collects CREATE INDEX's order-independent tail clauses.
type idxTail struct {
	nnd        bool
	opts       any
	tablespace string
}

func mergeIdxTail(dst, src *idxTail) *idxTail {
	if src.nnd {
		dst.nnd = true
	}
	if src.opts != nil {
		dst.opts = src.opts
	}
	if src.tablespace != "" {
		dst.tablespace = src.tablespace
	}
	return dst
}

func applyIndexOpts(ix *CreateIndexStmt, v any) {
	o, _ := v.(*indexOpts)
	if o == nil {
		return
	}
	ix.Fillfactor = o.fillfactor
	ix.GinPendingListLimit = o.ginPendingLimit
	ix.PagesPerRange = o.pagesPerRange
	ix.Buffering = o.buffering
	ix.DeduplicateItems = o.deduplicateItems
	ix.FastUpdate = o.fastUpdate
	ix.AutoSummarize = o.autoSummarize
	ix.WithOptionNames = o.names
}


// likeAllOpts is what `INCLUDING ALL` expands to in legacy's BodyOrder marker
// encoding — the nine option names in this exact order (internal/parser).
const likeAllOpts = ":+defaults:+identity:+generated:+constraints:+indexes:+comments:+statistics:+storage:+compression"

// excludeElem is one `col WITH op` item of an EXCLUDE constraint.
type excludeElem struct {
	col  string
	op   string
	cols []string // a parenthesised element: every identifier token inside, as legacy records it
}

// newExclusionConstraint builds the TableConstraintDef legacy produces for an
// EXCLUDE constraint. Legacy keeps the columns as a list but only ONE
// ExclusionOp (the first), and defaults Method to "btree" when USING is
// omitted (internal/parser/ddl.go).
func newExclusionConstraint(name, method string, elems []excludeElem, incl []string, where Expr, a *constrAttrs) *TableConstraintDef {
	var cols []string
	op := ""
	for _, e := range elems {
		if e.cols != nil {
			cols = append(cols, e.cols...)
		} else {
			cols = append(cols, e.col)
		}
		if op == "" {
			op = e.op
		}
	}
	if method == "" {
		method = "btree"
	}
	d := NewTableConstraintDef(name, cols, false)
	d.IsExclusion = true
	d.ExclusionOp = op
	d.Method = method
	d.IncludeColumns = incl
	d.ExclusionWhere = where
	if a != nil {
		d.Deferrable, d.InitiallyDeferred = a.deferrable, a.initiallyDeferred
	}
	return d
}

// callArgs carries a function call's argument list plus the per-argument
// VARIADIC flags, which FuncCall.Variadic keeps PARALLEL to Args.
//
// This exists rather than reusing opt_func_call_args (a plain []Expr) because
// VARIADIC has to attach to an individual argument. Only the name_or_call
// alternatives switch to it — they all share the `qualified_name '('` prefix,
// so they must move together — while ARRAY[...] and the SQL value functions,
// which cannot take VARIADIC, keep the plain list.
type callArgs struct {
	exprs    []Expr
	variadic []bool
	names    []string // nil without a named argument, else parallel to exprs
	array    Expr     // see FuncCall.VariadicArray
}

// callArg is one parsed argument before it joins the list.
type callArg struct {
	expr     Expr
	variadic bool
	name     string
	named    bool
	pos      int // of the name
}

// namedArg is param_name `=>` a_expr. The name comes as an expression, of which
// only a bare column reference is one.
func namedArg(l yyLexer, name Expr, arrowPos int, arrow string, value Expr) callArg {
	cr, ok := name.(*ColumnRef)
	if !ok || cr.Table != "" || cr.Schema != "" {
		raiseErr(l, &SyntaxError{Pos: arrowPos, Message: arrow})
		return callArg{expr: value}
	}
	return callArg{expr: value, name: cr.Column, named: true, pos: cr.Pos()}
}

func variadicArg(l yyLexer, pos int, a callArg) callArg {
	if a.variadic {
		raiseErr(l, &SyntaxError{Pos: pos, Message: "variadic"})
	}
	a.variadic = true
	return a
}

// more is called at the comma before a further argument: the one marked
// VARIADIC must be the last.
func (c *callArgs) more(l yyLexer, commaPos int) *callArgs {
	if c.explicitArray() {
		raiseErr(l, &SyntaxError{Pos: commaPos, Message: ","})
	}
	return c
}

// addName notes the name of the argument about to be appended, with
// ParseFuncOrColumn's checks.
func (c *callArgs) addName(l yyLexer, a callArg) {
	switch {
	case !a.named && c.names != nil:
		raiseErr(l, &SyntaxError{Pos: a.expr.Pos(), Message: "positional argument cannot follow named argument", Raw: true})
	case a.named:
		if c.names == nil {
			c.names = make([]string, len(c.exprs))
		} else if slices.Contains(c.names, a.name) {
			raiseErr(l, &SyntaxError{Pos: a.pos, Message: fmt.Sprintf("argument name \"%s\" used more than once", a.name), Raw: true})
		}
	default:
		return
	}
	c.names = append(c.names, a.name)
}

// appendTableArg is appendCallArg for calls in FROM and CALL, which keep a
// VARIADIC array whole.
func appendTableArg(l yyLexer, acc *callArgs, a callArg) *callArgs {
	if acc == nil {
		acc = &callArgs{}
	}
	acc.addName(l, a)
	acc.exprs = append(acc.exprs, a.expr)
	acc.variadic = append(acc.variadic, a.variadic)
	return acc
}

func tableFuncCall(pos int, name string, ca *callArgs, ord bool) *TableFuncRef {
	ref := newTableFuncRef(pos, name, nil, ord, nil)
	if ca != nil {
		ref.Args, ref.ArgNames, ref.Variadic = ca.exprs, ca.names, ca.explicitArray()
	}
	return ref
}

func rowsFromCall(pos int, name string, ca *callArgs) RowsFromEntry {
	if ca == nil {
		return RowsFromEntry{pos: pos, Name: name}
	}
	return RowsFromEntry{pos: pos, Name: name, Args: ca.exprs, ArgNames: ca.names, Variadic: ca.explicitArray()}
}

func callStmt(pos, namePos int, name ObjectName, ca *callArgs) *CallStmt {
	st := &CallStmt{pos: pos, NamePos: namePos, Name: name, Args: []Expr{}}
	if ca != nil {
		st.Args, st.ArgNames, st.Variadic = ca.exprs, ca.names, ca.explicitArray()
	}
	return st
}

// explicitArray reports whether the last argument was marked VARIADIC.
func (c *callArgs) explicitArray() bool {
	return len(c.variadic) > 0 && c.variadic[len(c.variadic)-1]
}

// appendCallArg adds one argument, reproducing legacy's VARIADIC array
// EXPANSION: `f(VARIADIC array[a,b])` becomes two arguments, each flagged
// variadic, rather than one array argument (internal/parser/select.go
// parseFuncCallTail, :4815-4875). Callers that skip the expansion produce a
// silently different Variadic slice.
func appendCallArg(l yyLexer, acc *callArgs, a callArg) *callArgs {
	if acc == nil {
		acc = &callArgs{}
	}
	if a.variadic && !a.named && acc.names == nil {
		// `VARIADIC array[a,b]::int[]` — legacy strips the array suffix and
		// pushes the ELEMENT type onto each expanded element as its own cast
		// (select.go:4846-4860), so the cast has to be unwrapped before the
		// expansion and re-applied afterwards.
		elemCast := ""
		expr := a.expr
		if ce, ok := expr.(*CastExpr); ok {
			if _, isArr := ce.Operand.(*ArrayConstructorExpr); isArr {
				elemCast = strings.TrimSuffix(ce.Type.Name, "[]")
				expr = ce.Operand
			}
		}
		if arr, ok := expr.(*ArrayConstructorExpr); ok {
			acc.array = a.expr
			for _, el := range arr.Elements {
				if elemCast != "" {
					el = NewCastExpr(el.Pos(), el, ObjectName{Name: elemCast}, nil)
				}
				acc.exprs = append(acc.exprs, el)
				acc.variadic = append(acc.variadic, true)
			}
			return acc
		}
	}
	return appendTableArg(l, acc, a)
}

// callFuncExpr builds a FuncCall from a callArgs carrier. NewFuncCall fills
// Variadic with one false per argument; the explicit flags replace that.
func callFuncExpr(pos int, name ObjectName, ca *callArgs) *FuncCall {
	if ca == nil {
		return NewFuncCall(pos, name, nil, false)
	}
	fc := NewFuncCall(pos, name, ca.exprs, false)
	fc.Variadic, fc.ArgNames, fc.VariadicArray = ca.variadic, ca.names, ca.array
	if name.Schema == "" {
		switch strings.ToLower(name.Name) {
		case "substring", "overlay", "position":
			// Legacy builds these as SPECIAL FORMS whichever way they are
			// spelled — `substring(x, 1, 2)` included — and never touches
			// Variadic. The keyword rules cannot own the comma spelling
			// (they would reduce/reduce against this path), so the
			// name-based call blanks it here.
			fc.Variadic = nil
		}
	}
	return fc
}

// eqFold is strings.EqualFold, exposed for grammar actions (the generated
// parser does not import strings).
func eqFold(a, b string) bool { return strings.EqualFold(a, b) }

// opClassRef is a per-column operator class plus whether it carried an option
// list. Legacy surfaces the option-carrying case separately, in
// CreateIndexStmt.OpClassWithOptions.
type opClassRef struct {
	name        string
	withOptions bool
}

// indexElem is one CREATE INDEX key column: either a NAME or an EXPRESSION,
// plus its per-column ordering options. Legacy keeps Columns / ColExprs /
// ColOrders as three PARALLEL slices, with Columns[i]=="" marking an
// expression column (internal/parser/ddl.go).
type indexElem struct {
	name  string
	expr  Expr
	order IndexColOrder
	// optsOpClass is the opclass NAME when it carried an option list
	// (`int4_ops(foo=1)`). CreateIndexStmt records only the first such name,
	// in OpClassWithOptions; the options themselves are discarded, as in legacy.
	optsOpClass string
}

// newIndexElem classifies a parsed key item. Parsing every item as an a_expr
// and classifying afterwards avoids the ColId-vs-expression ambiguity a
// two-alternative rule would introduce — the same trick arbiterFromExprs uses.
//
// A collation may arrive either from index_col's own opt_index_collate (the
// name form) or, for the parenthesised expression form, as a CollateExpr that
// a_expr already absorbed; legacy records both as ColOrders[i].Collation
// rather than as a CollateExpr node, so the wrapper is unwrapped here.
func newIndexElem(e Expr, collation string, opclass opClassRef, desc bool, nullsFirst *bool) indexElem {
	el := indexElem{order: IndexColOrder{Descending: desc, OpClass: opclass.name, Collation: collation}}
	if opclass.withOptions {
		el.optsOpClass = opclass.name
	}
	if ce, ok := e.(*CollateExpr); ok {
		el.order.Collation = ce.CollationName
		e = ce.Operand
	}
	if cr, ok := e.(*ColumnRef); ok && cr.Schema == "" && cr.Table == "" {
		el.name = cr.Column
	} else {
		el.expr = e
	}
	// DESC implies NULLS FIRST unless the clause says otherwise (PG default).
	el.order.NullsFirst = desc
	if nullsFirst != nil {
		el.order.NullsFirst = *nullsFirst
	}
	return el
}

// arbiterFromExprs turns an `ON CONFLICT ( ... )` item list into the legacy
// column/expression split. Parsing every item as an a_expr and classifying
// afterwards avoids the ColId-vs-a_expr ambiguity a two-alternative item rule
// would introduce: a bare unqualified ColumnRef IS the column form
// (Columns[i]=name, Exprs[i]=nil), anything else is an expression column
// (Columns[i]="", Exprs[i]=expr) — internal/parser/dml.go
// parseConflictTargetColumnList.
func arbiterFromExprs(items []Expr) *OnConflictTarget {
	cols := make([]string, len(items))
	exprs := make([]Expr, len(items))
	for i, e := range items {
		// `key COLLATE "C"` in an arbiter: legacy keeps the bare column.
		if ce, ok := e.(*CollateExpr); ok {
			e = ce.Operand
		}
		if cr, ok := e.(*ColumnRef); ok && cr.Schema == "" && cr.Table == "" {
			cols[i] = cr.Column
			continue
		}
		exprs[i] = e
	}
	t := NewOnConflictTarget(cols, "", nil)
	t.Exprs = exprs
	return t
}

// onConflictColumnTarget builds an `ON CONFLICT (cols)` arbiter with the Exprs
// slice legacy keeps PARALLEL to Columns — one entry per column, nil for a
// plain name, non-nil only for an expression column (internal/parser/dml.go
// parseConflictTargetColumnList). Leaving it nil made every column arbiter
// diverge as Exprs=∅ vs legacy's [∅]; NewOnConflictTarget's third parameter is
// `where`, not the expression list, so it has to be filled in afterwards.
func onConflictColumnTarget(cols []string) *OnConflictTarget {
	t := NewOnConflictTarget(cols, "", nil)
	t.Exprs = make([]Expr, len(cols))
	return t
}

// mergeTxModes folds a later transaction_mode_item into the accumulated set.
// `BEGIN ISOLATION LEVEL SERIALIZABLE, READ ONLY` used to keep only the first
// item because tx_mode_list's recursive alternative returned $1 unchanged, so
// every mode after the comma was silently dropped on the routed path. Later
// items win, matching legacy's sequential assignment (internal/parser/ddl.go
// transaction-mode loop); READ WRITE / NOT DEFERRABLE carry the zero value and
// therefore correctly leave the accumulated flags alone.
func mergeTxModes(acc, next *txModes) *txModes {
	if next == nil {
		return acc
	}
	if acc == nil {
		return next
	}
	if next.iso != "" {
		acc.iso = next.iso
	}
	if next.rwSet {
		acc.ro, acc.rwSet = next.ro, true
	}
	if next.def {
		acc.def = true
	}
	return acc
}

type partBound struct {
	from, to, inVals []Expr
	isDefault        bool
	// modulus/remainder carry the HASH partition bound
	// (`FOR VALUES WITH (modulus 4, remainder 0)`); PartitionOfClause keeps
	// them as a third mutually exclusive shape alongside IN and FROM/TO.
	modulus, remainder int64
	isHash             bool
}

// truncTargets carries TRUNCATE's relation list, whose entries each have their
// own ONLY flag — unlike drop_name_list, which is a bare name list.
type truncTargets struct {
	names []ObjectName
	only  []bool
}


// tableNotNull carries a table-level NOT NULL constraint element. Its three
// fields land in CreateTableStmt's parallel TableNotNullNames /
// TableNotNullCols / TableNotNullNoInherit slices; an unnamed one contributes
// an empty string to Names rather than being skipped, so the slices stay
// index-aligned.
type tableNotNull struct {
	name      string
	col       string
	noInherit bool
}

// partKey is one entry of a PARTITION BY key list.
type partKey struct {
	name      string      // plain column key; "" for an expression key
	pos       int         // byte offset of the column token; 0 for an expression key
	expr      Expr // expression key; nil for a plain column key
	opClass   string
	collation string
}

// newPartKey classifies one part_elem the way newIndexElem classifies an index
// key: a bare ColumnRef is a COLUMN key (recorded by name, with its position
// for M0134-0016b errposition), anything else is an EXPRESSION key. A COLLATE
// that rode in on the expression is unwrapped into its own field, because
// legacy records it in Collations rather than as a CollateExpr.
func newPartKey(e Expr, pos int, collation, opClass string) partKey {
	k := partKey{collation: collation, opClass: opClass}
	if ce, ok := e.(*CollateExpr); ok {
		k.collation = ce.CollationName
		e = ce.Operand
	}
	if cr, ok := e.(*ColumnRef); ok && cr.Schema == "" && cr.Table == "" {
		k.name, k.pos = cr.Column, pos
	} else {
		k.expr = e
	}
	return k
}

// partitionByFrom assembles the five parallel slices PartitionByClause keeps.
// partitionByFrom takes clausePos — the PARTITION keyword — separately from
// methodPos (RANGE/LIST/HASH), but only the SUB-partition context uses it:
// ddl.go leaves PartitionByClause.pos at zero for a top-level
// `CREATE TABLE ... PARTITION BY`, and sets it only for the clause that
// follows a PARTITION OF bound. Pass 0 for the top-level arm.
func partitionByFrom(clausePos int, method string, methodPos int, keys []partKey) *PartitionByClause {
	pb := NewPartitionByClause(upperIdent(method), nil)
	pb.pos = clausePos
	pb.MethodPos = methodPos
	for _, k := range keys {
		pb.KeyCols = append(pb.KeyCols, k.name)
		pb.KeyColPos = append(pb.KeyColPos, k.pos)
		pb.KeyExprs = append(pb.KeyExprs, k.expr)
		pb.OpClasses = append(pb.OpClasses, k.opClass)
		pb.Collations = append(pb.Collations, k.collation)
	}
	return pb
}

// specialFormCall builds a call that the grammar SYNTHESISES rather than
// parses as a function call — TRIM's btrim/ltrim/rtrim, AT TIME ZONE's
// timezone(). It cannot go through NewFuncCall: that ctor appends one Variadic
// flag per argument to match legacy's general function-call path, but legacy
// builds these special forms directly and never touches Variadic, so it stays
// nil. canonDump distinguishes nil from []bool{false,false}, so using the
// general ctor here diverges even when every form parses.
func specialFormCall(pos int, name string, args []Expr) *FuncCall {
	// The NAME carries the same offset as the call — select.go stamps both
	// from the keyword. Leaving ObjectName.pos at zero was invisible to
	// canonDump but is a real errposition for a failed argument coercion.
	fc := NewFuncCall(pos, ObjectName{pos: pos, Name: name}, args, false)
	fc.Variadic = nil
	return fc
}

// tzZone is the zone operand of AT TIME ZONE, unchanged. It used to degrade a
// zone written as `INTERVAL '<body>'` to a plain StringConst of that body, from
// a time when the interval parser could not read sub-day bodies. The interval
// parser reads them now, and the degraded string took the opposite sign: a
// string zone is a POSIX spec, where '-03:00' means three hours EAST, while
// INTERVAL '-03:00' means three hours west (timestamp_izone, M0149-0001h1a75).
func tzZone(_ yyLexer, zone Expr) Expr {
	return zone
}

// ctasSrc carries CREATE TABLE ... AS's source, which is either a query or a
// prepared statement. Exactly one field is non-nil.
type ctasSrc struct {
	sel  *SelectStmt
	exec *ExecuteStmt
}

// intoWrap turns `SELECT ... INTO name` into the CreateTableStmt legacy builds
// for it. The INTO target was recorded against the simple_select's SelectStmt
// (see lexerState.intoFor); the wrap happens here, at the SelectStmt rule, so
// the captured query already carries ORDER BY / LIMIT.
func intoWrap(l yyLexer, s Stmt) Stmt {
	ls, ok := l.(*lexerState)
	if !ok || ls.intoFor == nil {
		return s
	}
	sel, _ := s.(*SelectStmt)
	if sel == nil {
		return s
	}
	tgt, ok := ls.intoFor[sel]
	if !ok {
		return s
	}
	delete(ls.intoFor, sel)
	ct := NewCreateTableStmt(0, tgt.name, nil, nil)
	ct.SelectSource = sel
	ct.Temporary = tgt.temporary
	ct.Unlogged = tgt.unlogged
	return ct
}

// intoTarget is `SELECT ... INTO name` — the target plus the INTO token's own
// position, which an out-of-context INTO is reported at.
type intoTarget struct {
	name ObjectName
	pos  int
	// OptTempTableName's relpersistence (gram.y): TEMP / TEMPORARY /
	// {LOCAL|GLOBAL} TEMP[ORARY] make the target temporary, UNLOGGED
	// unlogged.
	temporary, unlogged bool
}

// checkStrayInto reports the SELECT ... INTO that legacy REJECTS by context.
// Only a top-level SELECT may carry one: intoWrap consumes the entry when it
// turns the query into a CreateTableStmt, so anything still in the map reached
// a cursor, a subquery, an INSERT source or a view body, and legacy raises
// there (select.go:223, one message per context).
//
// noPos is the selectIntoNoPos flag: a view body reports no caret at all.
func checkStrayInto(l yyLexer, sel *SelectStmt, msg string, noPos bool) bool {
	ls, ok := l.(*lexerState)
	if !ok || ls.intoFor == nil || sel == nil {
		return false
	}
	tgt, ok := ls.intoFor[sel]
	if !ok {
		return false
	}
	delete(ls.intoFor, sel)
	pos := tgt.pos
	if noPos {
		pos = -1
	}
	ls.raise(msg, true, pos)
	return true
}

// strayIntoLeft is the catch-all for the contexts that have no rule of their
// own to check in: after a successful parse, any entry still in the map is an
// INTO that never reached a top-level SELECT.
func strayIntoLeft(ls *lexerState) *SyntaxError {
	for _, tgt := range ls.intoFor {
		return &SyntaxError{
			Message: "SELECT ... INTO is not allowed here",
			Raw:     true,
			Pos:     tgt.pos,
		}
	}
	return nil
}

// parenTail is what follows a parenthesised left operand — a set operation,
// or a trailing ORDER BY / LIMIT / OFFSET.
type parenTail struct {
	op      *opSpec
	right   *SelectStmt
	orderBy []SortBy
	limit   *selectLimit
	locking any // []*LockingClause
}

// parenGroup reproduces legacy parseParenthesisedSelectStmt's wrapper
// (select.go:1043): the parenthesised query is stamped and hung under a FRESH
// node as SetOpOperand, and everything written after the ')' attaches to that
// node — never into the operand. A bare (unparenthesised) right branch of the
// set operation gives up its trailing ORDER BY / LIMIT / OFFSET to the wrapper,
// the same lift foldSetOps applies.
func parenGroup(l *lexerState, pos int, inner *SelectStmt, t *parenTail) *SelectStmt {
	inner.Parenthesized = true
	grp := NewSelectStmt(pos)
	grp.SetOpOperand = inner
	if t.op != nil {
		grp.SetOp = NewSetOpClause(t.op.pos, t.op.typ, t.op.all, t.right)
		if r := t.right; r != nil && !r.Parenthesized {
			if grp.OrderBy == nil && r.OrderBy != nil {
				grp.OrderBy, r.OrderBy = r.OrderBy, nil
			}
			liftLimit(grp, r)
		}
		return grp
	}
	grp.OrderBy = t.orderBy
	grp.Locking, _ = t.locking.([]*LockingClause)
	t.limit.apply(l, grp)
	return grp
}

// insRest carries INSERT's optional column list together with its source.
type insRest struct {
	cols       []string
	colPos     []int
	src        *insSrc
	overriding OverridingKind
}

// colidListPos returns the positions of the n names of a colid_list that follows
// the parenthesis at open.
func colidListPos(l yyLexer, open, n int) []int {
	ls, ok := l.(*lexerState)
	if !ok || n == 0 {
		return nil
	}
	i := sort.Search(len(ls.toks), func(i int) bool { return ls.toks[i].Pos > open })
	out := make([]int, 0, n)
	for ; i < len(ls.toks) && len(out) < n; i += 2 {
		out = append(out, ls.toks[i].Pos)
	}
	return out
}

// quantifiedAny builds `x op ANY|SOME (...)` the way legacy does
// (select.go:2300-2323, parseAnyTail): `= ANY` IS `IN` (AnyOp stays
// OpUnknown), `<> ANY` / `!= ANY` is the IN shape flagged NotEqualAny (an OR of
// inequalities — deliberately NOT NOT IN, which is an AND), and any other
// operator is carried as AnyOp. The same desugaring applies whether the right
// side is a list or a subquery; before this helper only the list path did it.
func quantifiedAny(l yyLexer, pos int, left Expr, op OpCode, sub *SelectStmt, list []Expr, listPos int) Expr {
	anyOp := op
	notEq := false
	switch op {
	case OpEq:
		anyOp = OpUnknown
	case OpNe:
		anyOp, notEq = OpUnknown, true
	}
	list, spliced, casts := unwrapAnyArray(l, list, listPos)
	ie := NewInExpr(pos, left, false, anyOp, false, sub, list)
	ie.NotEqualAny = notEq
	ie.Quantified = true
	ie.SplicedArray, ie.SplicedCasts = spliced, casts
	return ie
}

// quantifiedAll builds `x op ALL (...)` (gram.y's AEXPR_OP_ALL via
// make_scalar_array_op): the operator is carried as-is in AnyOp (no `=`
// demotion — ALL keeps the operator, unlike quantifiedAny) with AllOp
// selecting the AND fold. A direct `ALL (ARRAY[...])` list is spliced like
// quantifiedAny does, and InExpr.SplicedArray records that so the
// M0122-0015f array-operand check exempts it.
func quantifiedAll(l yyLexer, pos int, left Expr, op OpCode, list []Expr, listPos int) Expr {
	spliced, wasSplice, casts := unwrapAnyArray(l, list, listPos)
	ie := NewInExpr(pos, left, false, op, true, nil, spliced)
	ie.SplicedArray, ie.SplicedCasts = wasSplice, casts
	return ie
}

// unwrapAnyArray reproduces parseAnyTail's treatment of `ANY (ARRAY[...])`
// (select.go:2574-2606): when the right side is a DIRECT array constructor,
// legacy splices its elements into InExpr.List and DISCARDS any trailing
// `::type[]` casts. Legacy's test is TOKEN-literal — the two tokens after the
// '(' are ARRAY and '[' — so `((ARRAY[1]))` stays an ordinary expression
// there. The AST alone cannot tell those apart (the grammar's `'(' a_expr ')'`
// leaves no node), which is why the check goes back to the token stream at
// listPos, the position of the list's first terminal.
// unwrapAnyArray reproduces parseAnyTail's treatment of `ANY (ARRAY[...])`
// (select.go:2574-2606): when the right side is a DIRECT array constructor,
// legacy splices its elements into InExpr.List and DISCARDS any trailing
// `::type[]` casts. Legacy's test is TOKEN-literal — the two tokens after the
// '(' are ARRAY and '[' — so `((ARRAY[1]))` stays an ordinary expression
// there. The AST alone cannot tell those apart (the grammar's `'(' a_expr ')'`
// leaves no node), which is why the check goes back to the token stream at
// listPos, the position of the list's first terminal.
//
// The second result reports whether the splice happened. A spliced list is
// scalar-element by construction yet is PG's legal `op ANY (ARRAY[...])`
// (make_scalar_array_op takes the ARRAY syntax), so the caller records it on
// InExpr.SplicedArray to exempt it from the M0122-0015f non-array rejection. The
// third result names the discarded casts, outermost first (InExpr.SplicedCasts).
func unwrapAnyArray(l yyLexer, list []Expr, listPos int) ([]Expr, bool, []string) {
	if len(list) != 1 {
		return list, false, nil
	}
	if ls, ok := l.(*lexerState); ok && !ls.directArrayAt(listPos) {
		return list, false, nil
	}
	e := list[0]
	var casts []string
	for {
		c, ok := e.(*CastExpr)
		if !ok {
			break
		}
		name := strings.ToLower(c.Type.String())
		if len(c.Typmods) > 0 {
			name += "(typmod)" // names no type: the exact cast is not kept
		}
		casts = append(casts, name)
		e = c.Operand
	}
	if ac, ok := e.(*ArrayConstructorExpr); ok && len(ac.Elements) > 0 {
		return ac.Elements, true, casts
	}
	return list, false, nil
}

// copyColConstraints moves the constraint carrier's per-column fields onto a
// ColumnDef. It is the ONE place both CREATE TABLE and ALTER TABLE ADD COLUMN
// go through for the fields added since 2026-08-27, so the two siblings cannot
// drift again the way identity did.
// applyNotNullOccurrences runs PG's column-level NOT NULL conflict algorithm
// (parse_utilcmd.c transformColumnDefinition, via ddl.go's
// resolveColumnNotNull — the SAME function, not a second copy) and records
// its 42601 if the column's clauses conflict. It must run AFTER Primary /
// IdentityColumn / the type name are set, because the NO INHERIT prohibition
// depends on all three.
func applyNotNullOccurrences(l yyLexer, cd *ColumnDef, occ []colNotNullOccurrence) {
	if len(occ) == 0 {
		return
	}
	if err := resolveColumnNotNull(cd, occ); err != nil {
		if se, ok := err.(*SyntaxError); ok {
			raiseErr(l, se)
		}
	}
}

func copyColConstraints(cd *ColumnDef, collation, compression, nnName, uqName, checkName string, nnNoInherit, checkNoInherit bool, checkNotEnforced bool, storage string) {
	cd.Collation, cd.Compression = collation, compression
	cd.NotNullConstraintName, cd.UniqueConstraintName, cd.CheckConstraintName = nnName, uqName, checkName
	cd.NotNullNoInherit, cd.CheckNoInherit = nnNoInherit, checkNoInherit
	cd.CheckNotEnforced, cd.Storage = checkNotEnforced, storage
}

// partOfElem is one entry of `CREATE TABLE c PARTITION OF p ( ... )`. Legacy
// keeps these on the PartitionOfClause rather than as columns (ddl.go:3290-
// 3410): a named CHECK, and per-column NOT NULL / UNIQUE / DEFAULT / GENERATED
// overrides. The executor names an anonymous CHECK.
type partOfElem struct {
	col       string
	notNull   bool
	unique    bool
	def       Expr
	hasDef    bool
	genExpr   string
	hasGen    bool
	checkName string
	checkExpr string
	hasCheck  bool
}

func applyPartOfElems(poc *PartitionOfClause, elems []*partOfElem) {
	seen := map[string]bool{}
	for _, e := range elems {
		// Legacy flags the FIRST column that is listed twice (DuplicateColumn)
		// and lets the executor reject it.
		if !e.hasCheck && e.col != "" {
			if seen[e.col] && poc.DuplicateColumn == "" {
				poc.DuplicateColumn = e.col
			}
			seen[e.col] = true
		}
		switch {
		case e.hasCheck:
			poc.CheckConstraints = append(poc.CheckConstraints, PartitionCheckConstraint{Name: e.checkName, Expr: e.checkExpr})
		default:
			if e.notNull {
				poc.NotNullColumns = append(poc.NotNullColumns, e.col)
			}
			if e.unique {
				poc.UniqueColumns = append(poc.UniqueColumns, e.col)
			}
			if e.hasDef {
				poc.ColDefaults = append(poc.ColDefaults, PartitionColDefault{ColName: e.col, Expr: e.def})
			}
			if e.hasGen {
				poc.ColGeneratedExprs = append(poc.ColGeneratedExprs, PartitionColGenerated{ColName: e.col, Expr: e.genExpr})
			}
		}
	}
}

// tokenJoinLower is the text of an expression in PARTITION OF: the tokens
// between the two absolute positions, space-separated, keywords and unquoted
// identifiers lower-cased — `upper ( a ) = 'X'`.
func tokenJoinLower(l yyLexer, from, to int) string {
	ls, ok := l.(*lexerState)
	if !ok {
		return ""
	}
	var parts []string
	for _, tk := range ls.toks {
		if tk.Pos < from || tk.Pos >= to {
			continue
		}
		switch tk.Kind {
		case TokenStringLit:
			parts = append(parts, "'"+strings.ReplaceAll(tk.Value, "'", "''")+"'")
		case TokenQuotedIdent:
			parts = append(parts, sqlkeywords.QuoteIdentifier(tk.Value))
		default:
			parts = append(parts, strings.ToLower(tk.Value))
		}
	}
	return strings.Join(parts, " ")
}

// parenExcludeElem reproduces legacy's reading of a PARENTHESISED exclusion
// element, `(c2::circle) WITH &&` (ddl.go, the EXCLUDE token loop): it never
// parses the expression — it records every identifier token inside the parens
// as a column name and takes the FIRST operator token it meets as the
// element's operator, so `(c2::circle) WITH &&` yields Columns [c2 circle] and
// ExclusionOp "::". Reproduced from the token stream, bug for bug, because the
// AST is the migration's contract.
func parenExcludeElem(l yyLexer, from, to int, withOp string) excludeElem {
	el := excludeElem{op: withOp, cols: []string{}}
	ls, ok := l.(*lexerState)
	if !ok {
		return el
	}
	firstOp := ""
	for _, tk := range ls.toks {
		if tk.Pos < from || tk.Pos >= to {
			continue
		}
		switch tk.Kind {
		case TokenIdent, TokenKeyword:
			el.cols = append(el.cols, strings.ToLower(tk.Value))
		case TokenOperator:
			if firstOp == "" {
				firstOp = tk.Value
			}
		}
	}
	if firstOp != "" {
		el.op = firstOp
	}
	return el
}

// bitStringConst is decodeBitStringLit (expr.go) — the SAME function, not a
// second copy. The copy that stood here silently accepted `b'2'` and `x'Z'`,
// decoding the bad digit as zero, because it had no validation arm: an
// invalid digit is a 22P02, and only expr.go's version raises it.
// checkCopyEndpointDir mirrors copy.go's endpoint/direction pairing: STDIN
// belongs to COPY FROM and STDOUT to COPY TO. Upstream's grammar allows
// either word in either direction (gram.y copy_file_name maps both to a NULL
// filename), but goopg has always rejected the mismatch, and this is a
// package move, not the place to relax a shipping diagnostic.
// lastTokPos is the byte offset of the token most recently returned by the
// lexer — where a "something is missing here" error should point.
// seqRelOp marks an ALTER SEQUENCE clause that is really a RELATION
// operation, so buildAlterSequence can switch statement types.
type seqRelOp struct {
	kind string // "rename" | "owner" | "schema"
	name string
}

func altSeqRelOp(kind, name string) any { return &seqRelOp{kind: kind, name: name} }

// buildAlterSequence picks the statement type: an AlterTableStmt when the
// clause list carries a relation operation (RENAME / OWNER TO / SET SCHEMA),
// an AlterSequenceStmt otherwise. ddl.go makes the same split.
func buildAlterSequence(pos int, name ObjectName, ifExists bool, opts []any) Stmt {
	var rel []*seqRelOp
	var seq []any
	for _, o := range opts {
		if r, ok := o.(*seqRelOp); ok {
			rel = append(rel, r)
			continue
		}
		seq = append(seq, o)
	}
	if len(rel) == 0 {
		st := NewAlterSequenceStmt(pos, name, ifExists)
		applyAlterSeqOpts(st, seq)
		return st
	}
	st := NewAlterTableStmt(pos, name)
	st.IfExists = ifExists
	st.TagOverride = "ALTER SEQUENCE"
	for _, r := range rel {
		switch r.kind {
		case "rename":
			a := NewATAction(AlterTableRenameTable)
			a.NewName = r.name
			st.Actions = append(st.Actions, *a)
		case "owner":
			st.OwnerTo = r.name
		case "schema":
			st.SetSchema = r.name
		}
	}
	return st
}

// atActionAt re-anchors an already-built AlterTableAction. at_constraint
// reduces before the ADD that introduces it is visible, so its own first
// keyword is the wrong anchor for the position ddl.go records.
func atActionAt(v any, pos int) *AlterTableAction {
	a, _ := v.(*AlterTableAction)
	if a != nil {
		a.pos = pos
	}
	return a
}

func lastTokPos(l yyLexer) int {
	if ls, ok := l.(*lexerState); ok {
		return ls.lastPos
	}
	return 0
}

func checkCopyEndpointDir(l yyLexer, dir CopyDirection, ep *copyEndpoint, pos int) {
	switch {
	case ep.kind == CopyEndpointStdin && dir != CopyFrom:
		raiseErr(l, &SyntaxError{Pos: pos, Message: "STDIN is only valid with COPY FROM"})
	case ep.kind == CopyEndpointStdout && dir != CopyTo:
		raiseErr(l, &SyntaxError{Pos: pos, Message: "STDOUT is only valid with COPY TO"})
	}
}

func bitStringConst(l yyLexer, pos int, v string) Expr {
	e, err := decodeBitStringLit(Token{Kind: TokenBitStringLit, Value: v, Pos: pos})
	if err != nil {
		if se, ok := err.(*SyntaxError); ok {
			raiseErr(l, se)
		}
		return NewStringConst(pos, "")
	}
	return e
}

// mergeCtTail folds one CREATE TABLE trailing clause into the accumulated
// tail: option lists and INHERITS append, PARTITION BY / PARTITION OF replace.
// applyCtWith fills CreateTableStmt.With from a ct_tail WITH list AND derives
// WithOIDS from it, the way ddl.go does at each of its four CREATE TABLE
// arms. It exists because the two grammar arms (with and without a column
// list) each carried their own copy of the loop, and only the copies had the
// oids derivation missing — the recurring sibling-paths bug.
func applyCtWith(ct *CreateTableStmt, kvs []string) {
	for _, kv := range kvs {
		parts := splitKV(kv)
		if len(parts) == 0 {
			continue
		}
		if ct.With == nil {
			ct.With = map[string]string{}
		}
		if len(parts) == 1 {
			// A boolean flag written without a value — `WITH (oids)` — is
			// stored as "true" (ddl.go parseWithOptions), not dropped. The
			// same str_pair_list also serves RESET (n_distinct), where a bare
			// name is a NAME and must stay one, so the defaulting belongs
			// here rather than in the grammar rule.
			ct.With[parts[0]] = "true"
			continue
		}
		ct.With[parts[0]] = parts[1]
	}
	if v, ok := ct.With["oids"]; ok {
		ct.WithOIDS = !strings.EqualFold(v, "false") && v != "0"
	}
}

func mergeCtTail(dst, src *ctTail) *ctTail {
	dst.withKv = append(dst.withKv, src.withKv...)
	dst.inherits = append(dst.inherits, src.inherits...)
	if src.partition != nil {
		dst.partition = src.partition
	}
	if src.partOf.Name != "" {
		dst.partOf = src.partOf
		dst.fromVals, dst.toVals, dst.inVals, dst.bDefault = src.fromVals, src.toVals, src.inVals, src.bDefault
		dst.modulus, dst.remainder, dst.isHash = src.modulus, src.remainder, src.isHash
		dst.partOfElems = src.partOfElems
	}
	if src.onCommit != "" {
		dst.onCommit = src.onCommit
	}
	if src.accessMethod != "" {
		dst.accessMethod = src.accessMethod
	}
	return dst
}

// viewReloptions applies a CREATE VIEW `WITH (...)` list the way legacy's
// parseViewOptions does: security_barrier / security_invoker become *bool
// (present without a value = true; a value goes through the reloption boolean
// spellings), everything else is ignored.
func viewReloptions(cv *CreateViewStmt, kvs []string) {
	for _, kv := range kvs {
		name, val, hasVal := kv, "", false
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name, val, hasVal = kv[:i], kv[i+1:], true
		}
		b := true
		if hasVal {
			switch strings.ToLower(val) {
			case "true", "on", "yes", "1", "t", "y":
				b = true
			default:
				b = false
			}
		}
		switch strings.ToLower(name) {
		case "check_option":
			// `WITH (check_option[=local|cascaded])` is the reloption spelling
			// of `WITH [LOCAL|CASCADED] CHECK OPTION`. LOCAL is the only value
			// that is not cascaded: ddl.go:2612 defaults everything else —
			// absent, empty, misspelt, or the "true" a bare flag now carries —
			// to cascaded rather than raising, matching reloptions.c's enum
			// handling. Taking the value verbatim let `WITH (check_option)`
			// store "true".
			opt := "cascaded"
			if hasVal && strings.EqualFold(strings.Trim(val, "'"), "local") {
				opt = "local"
			}
			cv.CheckOption = opt
		case "security_barrier":
			v := b
			cv.SecurityBarrier = &v
		case "security_invoker":
			v := b
			cv.SecurityInvoker = &v
		}
	}
}

// nonNilExprs is the ARRAY[...] element-list convention: an empty constructor
// carries an empty slice, never nil.
func nonNilExprs(e []Expr) []Expr {
	if e == nil {
		return []Expr{}
	}
	return e
}

// insertTarget reproduces a legacy quirk of `INSERT INTO t AS alias (cols)`:
// with an alias present, the column list is recorded as the RangeVar's
// alias column list and InsertStmt.Columns stays nil.
func insertTarget(q qname, alias string, cols []string) (RangeVar, []string) {
	rv := rangeVarFromName(q, alias)
	if alias != "" && cols != nil {
		rv.Columns = cols
		return rv, nil
	}
	return rv, cols
}

// joinCheckTokens is legacy parseCheckExpr's capture: a PLAIN space join of the
// tokens between the parens — no spacing rules at all (`( y ) . a > 0`,
// `a in ( 1 , 2 )`) — with string literals re-quoted. Distinct from the
// generated-column join (joinLegacyTokens) and from the partition-of check
// join (tokenJoinLower).
func joinCheckTokens(l yyLexer, from, to int) string {
	ls, ok := l.(*lexerState)
	if !ok {
		return ""
	}
	var parts []string
	for _, tk := range ls.toks {
		if tk.Pos <= from || tk.Pos >= to {
			continue
		}
		if tk.Kind == TokenStringLit {
			parts = append(parts, "'"+strings.ReplaceAll(tk.Value, "'", "''")+"'")
		} else if tk.Kind == TokenQuotedIdent {
			parts = append(parts, sqlkeywords.QuoteIdentifier(tk.Value))
		} else {
			parts = append(parts, tk.Value)
		}
	}
	return strings.Join(parts, " ")
}

// tblCheckTail carries a table-level CHECK's trailer words.
type tblCheckTail struct {
	noInherit, notEnforced bool
}

// checkOpt carries CREATE VIEW's WITH ... CHECK OPTION plus the byte position
// of its WITH, so RawDef can stop there the way legacy's span does.
type checkOpt struct {
	opt string
	pos int
}

// multiSetRHS reproduces legacy's reading of a multi-column SET's right-hand
// side: a parenthesised list is always a RowExpr there, even with one element,
// while the expression grammar collapses `(1)` to `1`. The token at the RHS's
// first position says which was written.
func multiSetRHS(l yyLexer, e Expr, pos int) Expr {
	switch e.(type) {
	case *RowExpr, *SubqueryExpr:
		return e
	}
	if ls, ok := l.(*lexerState); ok {
		for _, tk := range ls.toks {
			if tk.Pos == pos {
				if tk.Kind == TokenSymbol && tk.Value == "(" {
					return NewRowExpr(pos, []Expr{e})
				}
				break
			}
		}
	}
	return e
}

// explainOpt is one `name [value]` entry of an EXPLAIN option list.
type explainOpt struct {
	name  string
	value string // "" = no value written
	has   bool
}

// applyExplainOpts reproduces legacy parseExplainOneOption: each boolean
// option sets its flag AND its Set marker (absent value = true, PG's boolean
// spellings otherwise), FORMAT requires TEXT/XML/JSON/YAML, and an unknown
// option or value is the same syntax error legacy raises.
func applyExplainOpts(l yyLexer, pos int, opts []*explainOpt) ExplainOptions {
	var o ExplainOptions
	fail := func(msg string) {
		if ls, ok := l.(*lexerState); ok && ls.err == nil {
			ls.err = &SyntaxError{Message: msg, Raw: true, Pos: pos}
		}
	}
	for _, e := range opts {
		name := strings.ToLower(e.name)
		if name == "format" {
			if !e.has {
				fail("FORMAT requires a value (TEXT, XML, JSON, or YAML)")
				continue
			}
			switch strings.ToLower(e.value) {
			case "text":
				o.Format = ExplainFormatText
			case "json":
				o.Format = ExplainFormatJSON
			case "xml":
				o.Format = ExplainFormatXML
			case "yaml":
				o.Format = ExplainFormatYAML
			default:
				fail(fmt.Sprintf("unsupported FORMAT %q (TEXT, XML, JSON, or YAML only)", e.value))
				continue
			}
			o.Set.Format = true
			continue
		}
		val := true
		if e.has {
			switch strings.ToLower(e.value) {
			case "true", "on", "1", "yes", "t", "y":
				val = true
			case "false", "off", "0", "no", "f", "n":
				val = false
			default:
				fail(fmt.Sprintf("invalid value for EXPLAIN option %q: %q", e.name, e.value))
				continue
			}
		}
		switch name {
		case "analyze", "analyse":
			o.Analyze, o.Set.Analyze = val, true
		case "verbose":
			o.Verbose, o.Set.Verbose = val, true
		case "costs":
			o.Costs, o.Set.Costs = val, true
		case "buffers":
			o.Buffers, o.Set.Buffers = val, true
		case "settings":
			o.Settings, o.Set.Settings = val, true
		case "timing":
			o.Timing, o.Set.Timing = val, true
		case "summary":
			o.Summary, o.Set.Summary = val, true
		case "generic_plan":
			o.GenericPlan, o.Set.GenericPlan = val, true
		case "wal":
			o.Wal, o.Set.Wal = val, true
		case "memory":
			o.Memory, o.Set.Memory = val, true
		default:
			fail(fmt.Sprintf("unknown EXPLAIN option %q", e.name))
		}
	}
	return o
}

// atConstrTail carries an ALTER TABLE constraint's trailing words. They are one
// FLAT left-recursive list rather than opt_constr_attrs + opt_not_valid,
// because NOT is followed by DEFERRABLE, VALID or ENFORCED and a two-part tail
// cannot tell them apart with one token of lookahead.
type atConstrTail struct {
	deferrable, initiallyDeferred bool
	hasDeferrability              bool
	notValid                      bool
	notValidPos                   int // byte offset of the NOT, for the ALTER CONSTRAINT rejection
	enforced, hasEnforceability   bool
	noInherit, hasInheritability  bool
}

// mergeATTailAt is mergeATTail with the attribute's source position, needed
// only by NOT VALID: ALTER CONSTRAINT rejects it with a caret under the NOT.
func mergeATTailAt(t *atConstrTail, w string, pos int) *atConstrTail {
	t = mergeATTail(t, w)
	if w == "not_valid" {
		t.notValidPos = pos
	}
	return t
}

func mergeATTail(t *atConstrTail, w string) *atConstrTail {
	if t == nil {
		t = &atConstrTail{}
	}
	switch w {
	case "deferrable":
		t.deferrable, t.hasDeferrability = true, true
	case "not_deferrable":
		t.deferrable, t.initiallyDeferred, t.hasDeferrability = false, false, true
	case "initially_deferred":
		t.deferrable, t.initiallyDeferred, t.hasDeferrability = true, true, true
	case "initially_immediate":
		t.initiallyDeferred, t.hasDeferrability = false, true
	case "not_valid":
		t.notValid = true
	case "not_enforced":
		t.enforced, t.hasEnforceability = false, true
	case "enforced":
		t.enforced, t.hasEnforceability = true, true
	case "no_inherit":
		t.noInherit, t.hasInheritability = true, true
	case "inherit":
		t.noInherit, t.hasInheritability = false, true
	}
	return t
}

// applyATTail copies the trailing words onto the action.
func applyATTail(a *AlterTableAction, t *atConstrTail) *AlterTableAction {
	if t == nil {
		return a
	}
	a.Deferrable, a.InitiallyDeferred = t.deferrable, t.initiallyDeferred
	a.NotValid, a.NoInherit = t.notValid, t.noInherit
	if t.hasEnforceability && !t.enforced {
		a.FKNotEnforced = true
	}
	return a
}

// applyATCheckTail is applyATTail for a CHECK, whose enforcement flag lives in
// CheckNotEnforced rather than FKNotEnforced.
func applyATCheckTail(a *AlterTableAction, t *atConstrTail) *AlterTableAction {
	applyATTail(a, t)
	if t != nil {
		a.FKNotEnforced = false
		a.CheckNotEnforced = t.hasEnforceability && !t.enforced
	}
	return a
}

// applyAlterConstraint maps the same tail onto ALTER CONSTRAINT's own flags,
// each category carrying its own "was written" marker.
func applyAlterConstraint(a *AlterTableAction, t *atConstrTail) *AlterTableAction {
	if t == nil {
		return a
	}
	a.AlterConstraintDeferrable = t.deferrable
	a.AlterConstraintInitiallyDeferred = t.initiallyDeferred
	a.AlterConstraintHasDeferrability = t.hasDeferrability
	a.AlterConstraintEnforced = t.enforced
	a.AlterConstraintHasEnforceability = t.hasEnforceability
	a.AlterConstraintNoInherit = t.noInherit
	a.AlterConstraintHasInheritability = t.hasInheritability
	return a
}

// atStatValue renders SET STATISTICS' number the way legacy stores it — as a
// STRING in CheckExpr, not a number field.
func atStatValue(n int64) string { return strconv.FormatInt(n, 10) }

// mustATTail coerces the boxed (possibly nil) tail carrier.
func mustATTail(v any) *atConstrTail {
	t, _ := v.(*atConstrTail)
	return t
}

// fnAttrs accumulates CREATE FUNCTION / PROCEDURE's attribute list. Legacy
// applies them in written order onto one statement, so the carrier mirrors the
// statement's own fields rather than a list of clauses.
type fnAttrs struct {
	// sawLanguage / twoItemAs / errMsg / errRaw carry the bookkeeping legacy's
	// option loop keeps in local variables (function.go parseCreateFunction).
	sawLanguage bool
	twoItemAs   bool
	errMsg      string
	errRaw      bool
	errPos      int
	language        string
	body            string
	linkSymbol      string
	hasBody         bool
	beginAtomic     bool
	isReturnForm    bool
	strict          bool
	volatility      string
	securityDefiner bool
	leakproof       bool
	window          bool
	parallel        string
	cost            string
	rows            string
	configOps       []FunctionConfigOp
}

func newFnAttrs() *fnAttrs { return &fnAttrs{volatility: "v", parallel: "u"} }

// fnAttrErr records the FIRST attribute-list error legacy would have raised.
// The grammar cannot fail mid-list (a reduce has already happened by then), so
// the error is carried to the statement rule and raised there.
func (a *fnAttrs) fail(msg string, raw bool, pos int) {
	if a.errMsg == "" {
		a.errMsg, a.errRaw, a.errPos = msg, raw, pos
	}
}

// fnAttrsCheck reports the error a completed CREATE FUNCTION / PROCEDURE
// attribute list carries, or "" when it is well formed. Two of these appear in
// the create_function_sql regress case and are raised by legacy AFTER a
// successful parse, so the grammar has to reproduce them explicitly:
//
//   - a body is MANDATORY ("expected AS $$body$$ ..."): legacy's option loop
//     falls into its default arm at end of input and rejects when it never saw
//     one.
//   - `AS 'a', 'b'` is only legal for LANGUAGE C ("only one AS item needed for
//     language %q"), with an unset language reported as "sql".
func fnAttrsCheck(l yyLexer, a *fnAttrs, what string) (string, bool, int) {
	if a.errMsg != "" {
		return a.errMsg, a.errRaw, a.errPos
	}
	if !a.hasBody {
		// Legacy stops on the token that ended the option loop, which for a
		// well-formed statement is the EOF/';' one.
		return "expected AS $$body$$ for CREATE " + what + " (got end of input)", false, endPos(l)
	}
	if a.twoItemAs {
		lang := strings.ToLower(a.language)
		if lang == "" {
			lang = "sql"
		}
		if lang != "c" {
			return fmt.Sprintf("only one AS item needed for language %q", lang), true, endPos(l)
		}
	}
	return "", false, 0
}

// endPos is the byte offset legacy reports for an error raised at end of
// statement: the position of the terminating token.
func endPos(l yyLexer) int {
	st, ok := l.(*lexerState)
	if !ok || len(st.toks) == 0 {
		return 0
	}
	return st.toks[len(st.toks)-1].Pos
}

func mustFnAttrs(v any) *fnAttrs {
	a, _ := v.(*fnAttrs)
	if a == nil {
		a = newFnAttrs()
	}
	return a
}

// applyFnAttrs copies the accumulated attributes onto a CREATE FUNCTION.
func applyFnAttrs(st *CreateFunctionStmt, a *fnAttrs) *CreateFunctionStmt {
	st.Language, st.Body, st.LinkSymbol = a.language, a.body, a.linkSymbol
	st.BeginAtomic, st.IsReturnForm = a.beginAtomic, a.isReturnForm
	st.Strict, st.Volatile = a.strict, a.volatility
	st.SecurityDefiner, st.Leakproof, st.Window = a.securityDefiner, a.leakproof, a.window
	st.Parallel, st.Cost, st.Rows = a.parallel, a.cost, a.rows
	st.ConfigOps = a.configOps
	return st
}

// applyProcAttrs is the procedure's subset — CreateProcedureStmt has no
// Leakproof / Parallel / Cost / Rows fields.
func applyProcAttrs(st *CreateProcedureStmt, a *fnAttrs) *CreateProcedureStmt {
	// CREATE PROCEDURE's attribute loop (function.go parseCreateProcedureTail)
	// handles LANGUAGE / AS / BEGIN ATOMIC / SET / RESET / [EXTERNAL]
	// SECURITY explicitly and sends every other attribute through
	// consumeFunctionAttribute, which DROPS it — only WINDOW and STRICT are
	// peeked at on the way past. So the volatility words, COST and ROWS
	// leave no trace on a procedure, and Volatile stays at its "v" default.
	st.Language, st.Body = a.language, a.body
	st.BeginAtomic = a.beginAtomic
	st.Strict, st.Window = a.strict, a.window
	st.SecurityDefiner = a.securityDefiner
	st.ConfigOps = a.configOps
	return st
}

// tableArgs turns a RETURNS TABLE (...) column list into the trailing OUT
// arguments legacy records it as.
func tableArgs(base []FunctionArg, cols []FunctionArg) []FunctionArg {
	for _, c := range cols {
		c.Mode, c.ModeExplicit = FuncArgOut, true
		base = append(base, c)
	}
	return base
}

// fnConfigUnset is the sentinel a SET clause returns for the two forms legacy
// records NO config op for: `SET x FROM CURRENT` and `SET x TO DEFAULT`
// (function.go parseFunctionConfigSetClause returns ok=false for both).
const fnConfigUnset = "\x00\x00unset"

// fnConfigVal is a function SET clause's value: the comma-joined atom text
// legacy records plus the typed list the executor flattens with the
// variable's flags. A nil *fnConfigVal is FROM CURRENT / TO DEFAULT.
type fnConfigVal struct {
	text string
	args []misc.SetArg
}

func fnConfigOf(n any) *fnConfigVal {
	cv, _ := n.(*fnConfigVal)
	return cv
}

// textOrUnset is the clause text, or fnConfigUnset for FROM CURRENT / TO
// DEFAULT (what ALTER FUNCTION ... SET SCHEMA receives for those).
func (cv *fnConfigVal) textOrUnset() string {
	if cv == nil {
		return fnConfigUnset
	}
	return cv.text
}

// op builds the SET config op for name. A nil receiver yields an op with an
// empty value, which callers drop.
func (cv *fnConfigVal) op(name string) FunctionConfigOp {
	if cv == nil {
		return NewFunctionConfigOp(false, false, name, fnConfigUnset)
	}
	op := NewFunctionConfigOp(false, false, name, cv.text)
	op.Args = cv.args
	return op
}

// fnReturn carries the three shapes of a RETURNS clause: a plain type, SETOF
// that type, or TABLE (cols) — which legacy folds into trailing OUT arguments.
type fnReturn struct {
	typ   ColumnType
	setof bool
	table bool
	cols  []FunctionArg
}

// colTypeOf converts the grammar's type carrier to the AST's column type.
// floatNormalized applies gram.y opt_float's precision fold AND its two
// out-of-range errors. Those are ereports from inside a production — 22023,
// not 42601 — so they cannot surface through yyLexer.Error, which rewrites
// everything into "syntax error at or near". raiseErr carries the code.
func floatNormalized(l yyLexer, name string, args []int64) (string, []int64) {
	n, a, err := normalizeFloatTypeName(name, args, 0)
	if ls, ok := l.(*lexerState); ok && err != nil {
		if se, ok2 := err.(*SyntaxError); ok2 {
			se.Pos = ls.lastConsumedPos()
		}
	}
	if err != nil {
		if se, ok := err.(*SyntaxError); ok {
			raiseErr(l, se)
		}
		return name, args
	}
	return n, a
}

// raiseErr records a fully-formed SyntaxError — message, Raw, Code and Hint
// together — as the parse's first error. l.raise cannot: it has no Code
// parameter, so an ereport-from-a-production error routed through it would
// silently become a 42601.
func raiseErr(l yyLexer, se *SyntaxError) {
	ls, ok := l.(*lexerState)
	if !ok || ls.err != nil {
		return
	}
	ls.err = se
}

// cast_typename folds array brackets into the name (castType.withArrays), but
// ColumnType keeps them in a separate flag, so they are split back out here.
// colTypeOf takes the TYPE NAME's byte offset because ColumnType.pos is an
// errposition (ddl.go's parseColumnType records it) and canonDump prints no
// positions, so a zero here was invisible to the whole differential suite.
func colTypeOf(l yyLexer, tw *typeWithArgs, pos int) ColumnType {
	name, args := tw.ct.name, tw.args
	if tw.ct.schema == "" && !tw.quoted {
		// FLOAT [ (p) ] -> float4/float8 with the precision folded into the
		// NAME (gram.y opt_float; ddl.go normalizeFloatTypeName). A schema
		// qualifier means a user type that merely happens to be called float.
		name, args = floatNormalized(l, name, args)
	}
	rejectOneByteCharTypmod(l, tw.quoted, tw.ct.schema, name, args, pos)
	elem, isArray := trimArrayTail(name)
	if !tw.quoted && tw.ct.schema == "" && len(args) == 0 &&
		(strings.EqualFold(elem, "char") || strings.EqualFold(elem, "character")) {
		// gram.y CharacterWithoutLength -> bpchar with typmod 1. ddl.go:5195
		// stamps it AFTER the array tail is split off, so `character[]` gets
		// it too — the copy in typmodsFor only ever saw the scalar cast form
		// and only knew the "char" spelling, which is why a `character[]`
		// argument came out as "char"[] (OID 1002) instead of character[]
		// (1014). `bpchar` written directly is deliberately NOT stamped.
		args = []int64{1}
	}
	ct := NewColumnType(tw.ct.schema, elem, args, isArray)
	ct.pos = pos
	return ct
}

// parallelCode maps PARALLEL's word to pg_proc.proparallel's one-byte code.
func parallelCode(s string) string {
	switch strings.ToLower(s) {
	case "safe":
		return "s"
	case "restricted":
		return "r"
	default:
		return "u"
	}
}

// fnDropBehavior mirrors parseDropFunctionTail's switch, which maps RESTRICT
// to DropDefault (not DropRestrict) — RESTRICT is already the default and
// legacy does not record it distinctly here.
func fnDropBehavior(s string) DropBehavior {
	if s == "cascade" {
		return DropCascade
	}
	return DropDefault
}

// dropProcNames reduces DROP PROCEDURE's extra targets to bare names:
// DropProcedureStmt keeps additional names only, without their arg lists.
func dropProcNames(extras []DropFunctionItem) []ObjectName {
	if len(extras) == 0 {
		return nil
	}
	out := make([]ObjectName, 0, len(extras))
	for _, e := range extras {
		out = append(out, e.Name)
	}
	return out
}

// joinBodyTokens renders every token from byte position `from` to the end of
// the fragment (stopping at a top-level ';') the way legacy's RETURN-form body
// does: tokenBodySQL per token, single spaces between.
func joinBodyTokens(l yyLexer, from int) string {
	st, ok := l.(*lexerState)
	if !ok {
		return ""
	}
	var parts []string
	for _, t := range st.toks {
		if t.Pos < from {
			continue
		}
		if t.Kind == TokenEOF {
			break
		}
		if t.Kind == TokenSymbol && t.Value == ";" {
			break
		}
		parts = append(parts, TokenBodySQL(t))
	}
	return strings.Join(parts, " ")
}

// isDefaultKeywordAt reports whether the token at byte position `pos` is the
// DEFAULT keyword itself rather than an identifier or string that happens to
// spell it. `SET x = DEFAULT` records no config op; `SET x = 'default'` does.
func isDefaultKeywordAt(l yyLexer, pos int) bool {
	st, ok := l.(*lexerState)
	if !ok {
		return false
	}
	for _, t := range st.toks {
		if t.Pos == pos {
			return t.Kind == TokenKeyword && t.Keyword == KwDefault
		}
	}
	return false
}

// exprIdentName recovers the bare identifier a named CALL argument was written
// with. The grammar has to accept a full a_expr on the left of `=>` (a ColId
// there is reduce/reduce-ambiguous with the positional form), so the name is
// extracted afterwards; anything that is not a bare column reference yields ""
// and the argument is treated as positional, which is what legacy does when
// the left side is not a TokenIdent.
func exprIdentName(e Expr) string {
	cr, ok := e.(*ColumnRef)
	if !ok || cr.Schema != "" || cr.Table != "" {
		return ""
	}
	return cr.Column
}

// implicitCharLen reproduces the implicit length-1 typmod a bare char /
// character / nchar / national character carries (ddl.go:5196). Any explicit
// typmod overwrites it; `bpchar` spelled directly is deliberately excluded and
// stays unbounded, exactly as legacy has it.
func implicitCharLen(l yyLexer, pos int, ct castType) []int64 {
	if st, ok := l.(*lexerState); ok {
		for _, t := range st.toks {
			if t.Pos == pos && t.Kind == TokenQuotedIdent {
				// `"char"` names PG's one-byte internal type, not bpchar, and
				// legacy leaves it unbounded (ddl.go:5195 excludes quoted).
				return ct.args
			}
		}
	}
	if len(ct.args) == 0 && ct.schema == "" &&
		(strings.EqualFold(ct.name, "char") || strings.EqualFold(ct.name, "character")) {
		return []int64{1}
	}
	return ct.args
}

// ivQual carries an interval type qualifier between the grammar rule that
// recognises it and the two packers. prec is -1 when no `(p)` was written.
type ivQual struct {
	hi, lo string
	prec   int
}

// colTypmodArgs applies a trailing `( N )` typmod. Interval is the one type
// where the number is not stored raw: legacy packs it with the full range mask
// (packIntervalColumnTypmod), so `interval(3)` and `numeric(3)` differ.
func colTypmodArgs(tw *typeWithArgs, n int64) []int64 {
	if strings.EqualFold(tw.ct.name, "interval") && tw.ct.schema == "" {
		if _, col, ok := IntervalQualTypmods("", "", int(n)); ok {
			return []int64{col}
		}
	}
	return []int64{n}
}

// trimArrayTail splits the `[]` suffixes cast_typename folds into a type name
// back into (element name, isArray) — the shape ColumnType stores.
func trimArrayTail(name string) (string, bool) {
	isArray := false
	for strings.HasSuffix(name, "[]") {
		name, isArray = strings.TrimSuffix(name, "[]"), true
	}
	return name, isArray
}

// tzSetStmt builds `SET [LOCAL] TIME ZONE v`, which legacy records as a plain
// SetStmt named "timezone". DEFAULT is a Default=true statement with an empty
// value, exactly as the generic `SET x = DEFAULT` path has it; LOCAL is an
// ordinary value word here, not a scope.
func tzSetStmt(local bool, v string) Stmt {
	// zone_value's DEFAULT and LOCAL both mean "no value": reset to the
	// default (gram.y builds a VAR_SET_DEFAULT for a NULL zone_value).
	if strings.EqualFold(v, "default") || strings.EqualFold(v, "local") {
		return NewSetStmt(0, local, "timezone", "", true)
	}
	return NewSetStmt(0, local, "timezone", v, false)
}

// tzIntervalQualOK is gram.y zone_value's check on the interval qualifier:
// only HOUR, MINUTE and HOUR TO MINUTE are allowed, without a precision.
func tzIntervalQualOK(q ivQual) bool {
	if q.prec >= 0 {
		return false
	}
	switch {
	case q.lo == "" || q.lo == q.hi:
		return q.hi == "hour" || q.hi == "minute"
	default:
		return q.hi == "hour" && q.lo == "minute"
	}
}

// tzIntervalValue is flatten_set_variable_args' TypeCast branch for SET TIME
// ZONE INTERVAL: interval_in(body, typmod), then interval_out, rendered as
// INTERVAL '<text>' — the form check_timezone parses. q.hi == "" with a
// precision is INTERVAL(p) 'x' (full range). A body interval_in would reject
// is passed through unchanged; check_timezone then rejects it.
func tzIntervalValue(body string, q ivQual) string {
	typmod := int64(-1)
	unit := "second"
	if q.hi != "" || q.prec >= 0 {
		_, col, ok := IntervalQualTypmods(q.hi, q.lo, q.prec)
		if !ok {
			return "INTERVAL '" + strings.ReplaceAll(body, "'", "''") + "'"
		}
		typmod = col
		if q.lo != "" {
			unit = q.lo
		} else if q.hi != "" {
			unit = q.hi
		}
	}
	months, days, micros, ok := ParseIntervalBodyWithDefault(body, unit)
	if !ok {
		return "INTERVAL '" + strings.ReplaceAll(body, "'", "''") + "'"
	}
	months, days, micros = datetime.AdjustIntervalForTypmod(months, days, micros, int32(typmod))
	return "INTERVAL '" + datetime.FormatInterval(months, days, micros) + "'"
}

// fetchSpec carries FETCH/MOVE's direction+count before they collapse into the
// two fields FetchStmt actually stores.
type fetchSpec struct {
	count   int64
	forward bool
	name    string
}

// fetchStmt builds FETCH, or the parsed-and-discarded CompatNoopStmt legacy
// records for MOVE (which reaches the executor as a no-op with an empty body).
func fetchStmt(pos int, v any, isMove bool) Stmt {
	if isMove {
		return NewCompatNoopStmt(pos, "MOVE")
	}
	f, _ := v.(*fetchSpec)
	if f == nil {
		f = &fetchSpec{count: 1, forward: true}
	}
	return NewFetchStmt(pos, f.name, f.count, f.forward)
}

// vacTarget / vacTargets carry VACUUM's and ANALYZE's `rel [(cols)]` list.
// Targets and TargetCols are PARALLEL slices, and a target with no column list
// contributes a nil entry rather than being skipped.
type vacTarget struct {
	name ObjectName
	cols []string
}

type vacTargets struct {
	names []ObjectName
	cols  [][]string
}

func appendVacTarget(t *vacTargets, one *vacTarget) *vacTargets {
	if t == nil {
		t = &vacTargets{}
	}
	t.names = append(t.names, one.name)
	t.cols = append(t.cols, one.cols)
	return t
}

// isFalseWord reports whether an option's value word is a FALSE spelling
// (legacy's defGetBoolean/parse_bool "false"/"off"). Legacy treats anything
// else — including an absent word — as true.
func isFalseWord(s string) bool { return strings.EqualFold(s, "false") || strings.EqualFold(s, "off") }

// vacuumNamedOpt handles the VACUUM options whose names are ordinary
// identifiers rather than keywords (parser.go parseVacuumOptionList). An
// unrecognised name is legacy's "unrecognised VACUUM option" error, but the
// grammar cannot raise from a closure, so it is left as a no-op and the
// statement simply carries no such flag — the same outcome the executor sees
// for an option goopg does not implement.
func vacuumNamedOpt(name, val string) func(*VacuumStmt) {
	switch strings.ToLower(name) {
	// The four keyword options are spelled as their own vacuum_opt_name
	// alternatives (they are type_func_name keywords, not ColIds) but land here
	// with the rest. Their value word is consumed and IGNORED by legacy.
	case "verbose":
		return func(v *VacuumStmt) { v.Verbose = true }
	case "analyze", "analyse":
		return func(v *VacuumStmt) { v.Analyze = true }
	case "full":
		return func(v *VacuumStmt) { v.Full = true }
	case "freeze":
		return func(v *VacuumStmt) { v.Freeze = true }
	case "truncate":
		return func(v *VacuumStmt) { v.NoTruncate = isFalseWord(val) }
	case "parallel":
		n := reloptInt(val)
		return func(v *VacuumStmt) { v.ParallelWorkers = n }
	case "disable_page_skipping":
		return func(v *VacuumStmt) { v.DisablePageSkipping = true }
	case "skip_database_stats":
		return func(v *VacuumStmt) { v.SkipDatabaseStats = true }
	case "only_database_stats":
		return func(v *VacuumStmt) { v.OnlyDatabaseStats = true }
	case "skip_locked":
		return func(v *VacuumStmt) { v.SkipLocked = true }
	case "index_cleanup":
		// Three-valued: true forces cleanup, false suppresses it, and the
		// default "auto" sets neither field.
		switch strings.ToLower(val) {
		case "true", "on":
			return func(v *VacuumStmt) { v.ForceIndexCleanup = true }
		case "false", "off":
			return func(v *VacuumStmt) { v.NoIndexCleanup = true }
		}
		return func(v *VacuumStmt) {}
	case "process_main":
		return func(v *VacuumStmt) { v.NoProcessMain = isFalseWord(val) }
	case "process_toast":
		return func(v *VacuumStmt) { v.NoProcessToast = isFalseWord(val) }
	case "buffer_usage_limit":
		return func(v *VacuumStmt) { v.BufferUsageLimit = val }
	}
	return func(v *VacuumStmt) {}
}

// typeNameOf renders a PREPARE parameter type back to the plain name legacy
// stores in ParamTypes (no schema, no typmod).
func typeNameOf(v any) string {
	tw, _ := v.(*typeWithArgs)
	if tw == nil {
		return ""
	}
	if tw.ct.schema != "" {
		return tw.ct.schema + "." + tw.ct.name
	}
	return tw.ct.name
}

// qnText renders a qualified name the way REINDEX's single Name field wants it.
func qnText(q qname) string {
	return strings.Join(q.parts, ".")
}

// vacuumAt re-creates the VACUUM carrier at the statement's real position.
// The option-list fold has to allocate the statement to accumulate into, and
// VacuumStmt.pos is unexported, so the flags are copied onto a correctly
// positioned node instead of mutating the original in place.
func vacuumAt(pos int, v any) *VacuumStmt {
	src, _ := v.(*VacuumStmt)
	if src == nil {
		return NewVacuumStmt(pos)
	}
	return NewVacuumStmtFrom(pos, src)
}

// mergeAction carries a MERGE WHEN clause's THEN branch until it is folded
// onto the clause. The three payload shapes (UPDATE assignments, INSERT
// columns+values, nothing) share one carrier because the grammar rule returns
// a single value.
type mergeAction struct {
	kind    MergeActionKind
	assigns []UpdateAssign
	cols    []string
	colPos  []int
	vals    []Expr

	overriding OverridingKind
}

func applyMergeAction(c *MergeWhenClause, v any) {
	a, _ := v.(*mergeAction)
	if a == nil {
		return
	}
	c.Action = a.kind
	c.UpdateAssigns = a.assigns
	c.InsertColumns, c.InsertColumnPos = a.cols, a.colPos
	c.InsertValues = a.vals
	c.Overriding = a.overriding
}

// mergeNotMatchedBy resolves `WHEN NOT MATCHED BY <word>`. Legacy accepts only
// SOURCE and TARGET and silently records NEITHER flag for anything else
// (parser.go parseMergeWhenClause's two acceptIdentKeyword calls), so an
// unknown word degrades to a plain NOT MATCHED rather than erroring.
func mergeNotMatchedBy(word string) *MergeWhenClause {
	switch strings.ToLower(word) {
	case "source":
		return NewMergeWhenClause(0, false, true, false)
	case "target":
		return NewMergeWhenClause(0, false, false, true)
	}
	return NewMergeWhenClause(0, false, false, false)
}

// kvPair carries one `NAME = value` option from CREATE TYPE ... AS RANGE.
// val is the raw token join legacy stores for SUBTYPE; last is the final
// dotted component, which is what it stores for the three name-valued options.
type kvPair struct {
	key  string
	val  string
	last string
}

func appendRangeOpt(list any, one *kvPair) []any {
	l, _ := list.([]any)
	return append(l, any(one))
}

func applyRangeOpts(st *CreateTypeStmt, v any) {
	opts, _ := v.([]any)
	for _, raw := range opts {
		o, ok := raw.(*kvPair)
		if !ok {
			continue
		}
		switch o.key {
		case "subtype":
			st.RangeSubtype = o.val
		case "multirange_type_name":
			st.RangeMultirangeName = o.last
		case "subtype_opclass":
			st.RangeOpclassName = o.last
		case "collation":
			st.RangeCollationName = o.last
		}
	}
}

// qnLastPart is the final component of a dotted name — legacy's parseObjectName
// followed by `.Name`, which DISCARDS the schema for these options.
func qnLastPart(q qname) string {
	if len(q.parts) == 0 {
		return ""
	}
	return q.parts[len(q.parts)-1]
}


// rawTypeSpan reproduces legacy's inner token scan: from the token at byte
// position `from`, join raw token values with single spaces until a top-level
// ',' or ')' or the word COLLATE. That is how CREATE TYPE stores a composite
// field's type and a range's SUBTYPE — as text, not as a parsed type.
func rawTypeSpan(l yyLexer, from int) string {
	st, ok := l.(*lexerState)
	if !ok {
		return ""
	}
	var parts []string
	depth := 0
	for _, t := range st.toks {
		if t.Pos < from {
			continue
		}
		if t.Kind == TokenEOF {
			break
		}
		if t.Kind == TokenSymbol {
			switch t.Value {
			case "(":
				depth++
			case ")":
				if depth == 0 {
					return strings.Join(parts, " ")
				}
				depth--
			case ",", ";":
				if depth == 0 && t.Value == "," {
					return strings.Join(parts, " ")
				}
				if t.Value == ";" {
					return strings.Join(parts, " ")
				}
			}
		}
		if depth == 0 && t.Kind != TokenSymbol {
			// COLLATE opens the next clause; CASCADE / RESTRICT end an ALTER
			// TYPE attribute subcommand (parseAttrTypeTokens stops on all
			// three), and none of them can be part of a type name.
			switch strings.ToLower(t.Value) {
			// COLLATE opens the next clause, CASCADE / RESTRICT end an ALTER
			// TYPE attribute subcommand, and AS separates a cast's two type
			// names — none can be part of a type name itself.
			case "collate", "cascade", "restrict", "as":
				return strings.Join(parts, " ")
			}
		}
		parts = append(parts, t.Value)
	}
	return strings.Join(parts, " ")
}

// domainOp is one CREATE DOMAIN constraint clause, applied in written order.
type domainOp func(*CreateDomainStmt)

// domainNullClause is one [CONSTRAINT name] NOT NULL / NULL element of a
// CREATE DOMAIN, applied in order by applyDomainConstraints so DefineDomain's
// nullDefined checks see them in written order (M0110-0001e).
type domainNullClause struct {
	notNull bool
	name    string
	pos     int
}

func domainNull(notNull bool, name string, pos int) domainNullClause {
	return domainNullClause{notNull: notNull, name: name, pos: pos}
}

// domainCollate is CREATE DOMAIN's COLLATE clause (M0110-0001e1).
func domainCollate(n ObjectName) domainOp {
	return func(d *CreateDomainStmt) { d.Collation = &n }
}

func domainDefault(e Expr) domainOp {
	return func(d *CreateDomainStmt) { d.Default = e }
}

func domainNoop() domainOp { return func(*CreateDomainStmt) {} }

// domainCheck rebuilds the two shapes legacy stores for a domain CHECK: the
// membership list of `CHECK (VALUE IN (...))` (Expr empty, InValues filled) and
// otherwise the raw token join of the body, with VALUE upper-cased and string
// literals re-quoted (ddl.go parseDomainCheckExpr / tryParseCheckInValues).
// The adapter has already folded `CHECK ( ... )` into one terminal whose pos is
// the '(', so the body is read back out of the token stream here.
func domainCheck(l yyLexer, name string, openParen int) domainOp {
	expr, vals := domainCheckParts(l, openParen)
	return func(d *CreateDomainStmt) {
		d.Checks = append(d.Checks, NewDomainCheckClause(name, expr, vals))
	}
}

// domainCheckParts is the shared reader behind CREATE DOMAIN's check list and
// ALTER DOMAIN ADD CONSTRAINT: exactly one of (expr, inValues) is populated.
func domainCheckParts(l yyLexer, openParen int) (string, []string) {
	st, ok := l.(*lexerState)
	if !ok {
		return "", nil
	}
	if vals, ok := domainCheckInValues(st, openParen); ok {
		return "", vals
	}
	var parts []string
	depth := 0
	for _, t := range st.toks {
		if t.Pos < openParen {
			continue
		}
		if t.Kind == TokenSymbol && t.Value == "(" {
			depth++
			if depth == 1 {
				continue // the CHECK's own opening paren is not part of the text
			}
		} else if t.Kind == TokenSymbol && t.Value == ")" {
			depth--
			if depth == 0 {
				break
			}
		}
		switch {
		case t.Kind == TokenStringLit:
			parts = append(parts, "'"+strings.ReplaceAll(t.Value, "'", "''")+"'")
		case (t.Kind == TokenIdent || t.Kind == TokenKeyword) && strings.EqualFold(t.Value, "value"):
			parts = append(parts, "VALUE")
		default:
			parts = append(parts, t.Value)
		}
	}
	return strings.Join(parts, " "), nil
}

// domainCheckInValues recognises `( VALUE [::type] IN ( v, ... ) )` and returns
// the raw literal values. Anything else falls back to the text form.
func domainCheckInValues(st *lexerState, openParen int) ([]string, bool) {
	i := 0
	for ; i < len(st.toks); i++ {
		if st.toks[i].Pos >= openParen {
			break
		}
	}
	next := func() Token {
		if i < len(st.toks) {
			t := st.toks[i]
			i++
			return t
		}
		return Token{Kind: TokenEOF}
	}
	if t := next(); t.Kind != TokenSymbol || t.Value != "(" {
		return nil, false
	}
	t := next()
	if !strings.EqualFold(t.Value, "value") {
		return nil, false
	}
	t = next()
	if t.Kind == TokenOperator && t.Value == "::" {
		// Skip a cast target of one or two tokens (`::text`, `::character
		// varying`); anything longer is not a shape legacy recognises either.
		t = next()
		if t.Kind == TokenIdent || t.Kind == TokenKeyword {
			t = next()
		}
	}
	if !strings.EqualFold(t.Value, "in") {
		return nil, false
	}
	if t := next(); t.Kind != TokenSymbol || t.Value != "(" {
		return nil, false
	}
	var vals []string
	for {
		t = next()
		switch t.Kind {
		case TokenStringLit, TokenIntLit, TokenNumericLit:
			vals = append(vals, t.Value)
		case TokenKeyword:
			if t.Keyword != KwTrue && t.Keyword != KwFalse {
				return nil, false
			}
			vals = append(vals, t.Value)
		default:
			return nil, false
		}
		t = next()
		if t.Kind == TokenSymbol && t.Value == "," {
			continue
		}
		if t.Kind == TokenSymbol && t.Value == ")" {
			return vals, true
		}
		return nil, false
	}
}

func applyDomainConstraints(st *CreateDomainStmt, v any) {
	ops, _ := v.([]any)
	nullDefined := false
	for _, o := range ops {
		switch f := o.(type) {
		case domainOp:
			f(st)
		case domainNullClause:
			// typecmds.c DefineDomain CONSTR_NOTNULL / CONSTR_NULL: a second
			// NULL-ness clause is "conflicting" when it flips the setting and
			// "redundant" for a repeated NOT NULL. M0110-0001e.
			if nullDefined && st.NullClauseError == nil {
				switch {
				case f.notNull && !st.NotNull, !f.notNull && st.NotNull:
					st.NullClauseError = &DomainNullError{Code: "42601", Message: "conflicting NULL/NOT NULL constraints", Pos: f.pos}
				case f.notNull:
					st.NullClauseError = &DomainNullError{Code: "42P17", Message: "redundant NOT NULL constraint definition", Pos: f.pos}
				}
			}
			nullDefined = true
			st.NotNull = f.notNull
			if f.notNull {
				st.NotNullName = f.name
			} else {
				st.NotNullName = ""
			}
		}
	}
}

// seqOp is one CREATE SEQUENCE option, applied in written order.
type seqOp func(*CreateSequenceStmt)

func seqDataType(name string) seqOp {
	n := lowerIdent(name)
	return func(s *CreateSequenceStmt) { s.DataType = n }
}

func seqInt(which string, n int64) seqOp {
	v := n
	return func(s *CreateSequenceStmt) {
		switch which {
		case "increment":
			s.Increment = &v
		case "minvalue":
			s.MinValue = &v
		case "maxvalue":
			s.MaxValue = &v
		case "start":
			s.Start = &v
		case "cache":
			s.Cache = &v
		}
	}
}

func seqCycle() seqOp { return func(s *CreateSequenceStmt) { s.Cycle = true } }

// seqNoop is NO MINVALUE / NO MAXVALUE / NO CYCLE: legacy consumes the word
// pair and records nothing at all, so a later NO CYCLE does NOT undo an
// earlier CYCLE.
func seqNoop() seqOp { return func(*CreateSequenceStmt) {} }

func seqOwnedBy(owner string) seqOp {
	o := owner
	return func(s *CreateSequenceStmt) { s.OwnedBy = o }
}

// seqOwnerName renders OWNED BY's target. NONE is the "no owner" spelling and
// stores an empty string, not the word.
func seqOwnerName(q qname) string {
	if len(q.parts) == 1 && strings.EqualFold(q.parts[0], "none") {
		return ""
	}
	return strings.Join(q.parts, ".")
}

func applySeqOpts(st *CreateSequenceStmt, v any) {
	ops, _ := v.([]any)
	for _, o := range ops {
		if f, ok := o.(seqOp); ok {
			f(st)
		}
	}
}

// twoItemAS reports whether the AS body at byte position `pos` is followed by a
// comma — the LANGUAGE C two-item form. Legacy sets its flag on the COMMA
// alone, whether or not a second string actually follows (function.go:145-150),
// so the check is on the token stream rather than on the parsed list.
func twoItemAS(l yyLexer, pos int) bool {
	st, ok := l.(*lexerState)
	if !ok {
		return false
	}
	for i, t := range st.toks {
		if t.Pos == pos {
			return i+1 < len(st.toks) &&
				st.toks[i+1].Kind == TokenSymbol && st.toks[i+1].Value == ","
		}
	}
	return false
}

// trigEvent is one INSERT / UPDATE [OF cols] / DELETE / TRUNCATE entry of a
// trigger's event list. The column list belongs to UPDATE only, and legacy
// accumulates every event's columns into ONE flat UpdateColumns slice.
type trigEvent struct {
	name string
	cols []string
}

func appendTrigEvent(list any, one *trigEvent) []any {
	l, _ := list.([]any)
	return append(l, any(one))
}

// constrDefer carries a CONSTRAINT trigger's [NOT] DEFERRABLE / INITIALLY
// trailer, which only the CONSTRAINT form reads.
type constrDefer struct {
	deferrable   bool
	initDeferred bool
}

func initiallyDeferred(word string) bool { return strings.EqualFold(word, "deferred") }

// trigForEach carries FOR [EACH] ROW|STATEMENT. A nil pointer means the clause
// was absent, which legacy leaves as ForEachRow=false — the same value
// STATEMENT gives, so the two are indistinguishable in the AST.
type trigForEach struct{ row bool }

func trigForEachOf(word string) *trigForEach {
	return &trigForEach{row: strings.EqualFold(word, "row")}
}

// trigTiming maps BEFORE / AFTER / INSTEAD to the AST's enum. An unrecognised
// word yields 0, which the statement rule turns into legacy's error.
func trigTiming(word string) int {
	switch strings.ToLower(word) {
	case "before":
		return int(TriggerBefore)
	case "after":
		return int(TriggerAfter)
	case "instead":
		return int(TriggerInsteadOf)
	}
	return 0
}

// trigTransition is one REFERENCING entry; which side it names is decided by
// its first word, and an unrecognised word is legacy's "expected OLD or NEW".
type trigTransition2 struct {
	old  bool
	new_ bool
	name string
}

func trigTransition(side, name string) any {
	switch strings.ToLower(side) {
	case "old":
		return &trigTransition2{old: true, name: name}
	case "new":
		return &trigTransition2{new_: true, name: name}
	}
	return &trigTransition2{name: name}
}

// buildTrigger assembles CREATE [CONSTRAINT] TRIGGER from the pieces the
// grammar collected. Everything here mirrors parseCreateTriggerTail's field
// assignments; nothing is inferred.
func buildTrigger(pos int, name string, table ObjectName, isConstraint bool,
	timing int, events any, deferAny any, refs any,
	eachAny any, when Expr, fn ObjectName, args []string) Stmt {
	st := NewCreateTriggerStmt(pos, name, table, isConstraint)
	st.Timing = TriggerTiming(timing)
	defer_, _ := deferAny.(*constrDefer)
	each, _ := eachAny.(*trigForEach)
	for _, raw := range asAnySlice(events) {
		e, ok := raw.(*trigEvent)
		if !ok {
			continue
		}
		st.Events = append(st.Events, e.name)
		st.UpdateColumns = append(st.UpdateColumns, e.cols...)
	}
	if defer_ != nil {
		st.Deferrable, st.InitDeferred = defer_.deferrable, defer_.initDeferred
	}
	for _, raw := range asAnySlice(refs) {
		r, ok := raw.(*trigTransition2)
		if !ok {
			continue
		}
		if r.old {
			st.OldTransitionTable = r.name
		} else if r.new_ {
			st.NewTransitionTable = r.name
		}
	}
	if each != nil {
		st.ForEachRow = each.row
	}
	st.WhenExpr = when
	st.FuncName = fn
	st.FuncArgs = args
	return st
}

func asAnySlice(v any) []any {
	l, _ := v.([]any)
	return l
}

// commentAt re-stamps a COMMENT ON statement with its real position: the
// object-kind rule builds the node before the statement's position is known,
// and CommentOnStmt.pos is unexported.
func commentAt(pos int, cs *CommentOnStmt) Stmt {
	out := NewCommentOnStmt(pos, cs.ObjKind, cs.ObjName, cs.SubName)
	out.Args, out.CastSource, out.CastTarget, out.Description = cs.Args, cs.CastSource, cs.CastTarget, cs.Description
	return out
}

// commentColumn splits `COMMENT ON COLUMN a.b[.c]` the way parseCommentOnTail
// does: the LAST component is the column, and a two-part name leaves the schema
// empty rather than treating the first part as one.
func commentColumn(q qname) *CommentOnStmt {
	parts := q.parts
	if len(parts) < 2 {
		return NewCommentOnStmt(0, "column", ObjectName{}, strings.Join(parts, "."))
	}
	col := parts[len(parts)-1]
	rest := parts[:len(parts)-1]
	name := ObjectName{Name: rest[len(rest)-1]}
	if len(rest) > 1 {
		name.Schema = rest[len(rest)-2]
	}
	return NewCommentOnStmt(0, "column", name, col)
}

// commentConstraint — `ON DOMAIN` switches the kind, which is the only place
// the two constraint flavours differ.
func commentConstraint(name string, onDomain bool, table ObjectName) *CommentOnStmt {
	kind := "constraint"
	if onDomain {
		kind = "domain constraint"
	}
	return NewCommentOnStmt(0, kind, table, name)
}

func commentCast(src, dst string) *CommentOnStmt {
	cs := NewCommentOnStmt(0, "cast", ObjectName{}, "")
	cs.CastSource, cs.CastTarget = src, dst
	return cs
}

// alterFnOp is one ALTER FUNCTION action, applied in written order.
type alterFnOp func(*AlterFunctionStmt)

func alterFnVolatile(v string) alterFnOp {
	s := v
	return func(a *AlterFunctionStmt) { a.Volatile = &s }
}

func alterFnStrict(v bool) alterFnOp {
	b := v
	return func(a *AlterFunctionStmt) { a.Strict = &b }
}

func alterFnLeakproof(v bool) alterFnOp {
	b := v
	return func(a *AlterFunctionStmt) { a.Leakproof = &b }
}

func alterFnSecurity(v bool) alterFnOp {
	b := v
	return func(a *AlterFunctionStmt) { a.SecurityDefiner = &b }
}

func alterFnNoop() alterFnOp { return func(*AlterFunctionStmt) {} }

func alterFnOwner(name string) alterFnOp {
	n := name
	return func(a *AlterFunctionStmt) { a.NewOwner = n }
}

// alterFnOwnerName maps the three self-referential role spellings to the
// sentinel legacy stores for them.
func alterFnOwnerName(name string) string {
	switch strings.ToLower(name) {
	case "current_user", "session_user", "current_role":
		return "current_user"
	}
	return name
}

func alterFnRename(name string) alterFnOp {
	n := name
	return func(a *AlterFunctionStmt) { a.RenameTo = n }
}

func alterFnSchema(name string) alterFnOp {
	n := name
	return func(a *AlterFunctionStmt) { a.NewSchema = n }
}

// alterFnConfig records a SET/RESET clause. keep is false for the two forms
// legacy drops (`FROM CURRENT`, `TO DEFAULT`).
func alterFnConfig(op FunctionConfigOp, keep bool) alterFnOp {
	if !keep {
		return alterFnNoop()
	}
	o := op
	return func(a *AlterFunctionStmt) { a.ConfigOps = append(a.ConfigOps, o) }
}

func applyAlterFnActions(st *AlterFunctionStmt, v any) {
	for _, raw := range asAnySlice(v) {
		if f, ok := raw.(alterFnOp); ok {
			f(st)
		}
	}
}

// dropWithArgs builds the DROP AGGREGATE / DROP OPERATOR shape: one name plus
// a signature stored in ArgTypes.
func dropWithArgs(pos int, kind string, ifExists bool, q qname, args []string, behavior DropBehavior) Stmt {
	st := NewDropCompatStmt(pos, kind, ifExists, []ObjectName{objectNameFromQn(q)}, behavior)
	SetDropCompatExtras(st, args, "", nil, "", "")
	return st
}

// firstArg keeps only the head of a signature list, which is what a
// DropCompatStmt records for an aggregate.
func firstArg(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	return args[:1]
}

// buildView assembles CREATE [OR REPLACE] [TEMP] VIEW. The two grammar
// alternatives exist only to keep the optional modifier in one position, so
// the body lives here rather than being written twice.
func buildView(l yyLexer, orReplace bool, modifier any, q qname, cols []string, with []string, sel Stmt, check any) Stmt {
	// objectNameFromQn, not a seventh open-coded copy of it: the copies were
	// what dropped qname.pos on every statement name.
	name := objectNameFromQn(q)
	s, _ := sel.(*SelectStmt)
	// A view body may not contain SELECT INTO, and legacy reports it with its
	// OWN message and no caret (ddl.go:2632, selectIntoNoPos).
	checkStrayInto(l, s, "views must not contain SELECT INTO", true)
	cv := NewCreateViewStmt(name, cols, s)
	cv.OrReplace = orReplace
	// opt_create_modifier is shared with CREATE TABLE, which also accepts
	// UNLOGGED; a view records only the temp flag.
	if pfx, _ := modifier.(*createPrefix); pfx != nil {
		cv.Temporary = pfx.temporary
	}
	viewReloptions(cv, with)
	st := l.(*lexerState)
	co, _ := check.(*checkOpt)
	// The trailing WITH CHECK OPTION only OVERWRITES what the reloption list
	// may already have set: viewReloptions runs first, and an absent trailer
	// carries an empty string that would erase `WITH (check_option = ...)`.
	if co != nil && co.opt != "" {
		cv.CheckOption = co.opt
		if co.pos >= 0 {
			// RawDef stops at WITH: legacy's span excludes the option.
			cv.RawDef = st.spanTextUpTo(co.pos)
			return cv
		}
	}
	cv.RawDef = st.spanTextUpTo(st.fragEnd)
	return cv
}

// rewriteIndirectionStars runs legacy's end-of-parseSelect rewrite: every
// `(f(x)).*` target becomes a synthetic `__irs_N`-aliased table-function FROM
// entry plus a qualified star. Sharing RewriteIndirectionStarTargets
// rather than reimplementing it keeps the alias numbering (which is the TARGET
// INDEX, not a running counter) and the aggregate rejection identical.
func rewriteIndirectionStars(l yyLexer, s *SelectStmt) error {
	if s == nil {
		return nil
	}
	if err := RewriteIndirectionStarTargets(s, nil); err != nil {
		if st, ok := l.(*lexerState); ok {
			var se *SyntaxError
			if errors.As(err, &se) {
				st.raise(se.Message, se.Raw, se.Pos)
				return err
			}
			st.raise(err.Error(), true, 0)
		}
		return err
	}
	return nil
}

// extOp is one CREATE EXTENSION option, applied in written order.
type extOp func(*CreateExtensionStmt)

func extSchema(name string, pos int) extOp {
	n := name
	return func(e *CreateExtensionStmt) { e.once("schema", pos); e.Schema = n }
}

func extVersion(v string, pos int) extOp {
	s := v
	return func(e *CreateExtensionStmt) { e.once("version", pos); e.Version = s }
}

func extCascade(pos int) extOp {
	return func(e *CreateExtensionStmt) { e.once("cascade", pos); e.Cascade = true }
}

func newAlterExtensionStmt(pos int, name string, opts any) *AlterExtensionStmt {
	s := &AlterExtensionStmt{pos: pos, Name: name}
	applyExtOpts(&s.Options, opts)
	return s
}

// extContents is ALTER EXTENSION ... ADD / DROP of a member.
func extContents(pos int, name string, add bool, member Stmt) *AlterExtensionContentsStmt {
	return &AlterExtensionContentsStmt{pos: pos, Name: name, Add: add, Member: member}
}

func applyExtOpts(st *CreateExtensionStmt, v any) {
	for _, raw := range asAnySlice(v) {
		if f, ok := raw.(extOp); ok {
			f(st)
		}
	}
}

// altSeqOp is one ALTER SEQUENCE option. Unlike CREATE SEQUENCE's, the NO
// forms are RECORDED: a sequence already has values, so "reset to the type
// default" is a different statement from "leave unchanged".
type altSeqOp func(*AlterSequenceStmt)

func altSeqDataType(name string) altSeqOp {
	n := lowerIdent(name)
	return func(s *AlterSequenceStmt) { s.DataType = n }
}

func altSeqInt(which string, n int64) altSeqOp {
	v := n
	return func(s *AlterSequenceStmt) {
		switch which {
		case "increment":
			s.Increment = &v
		case "minvalue":
			s.MinValue = &v
		case "maxvalue":
			s.MaxValue = &v
		case "start":
			s.StartWith = &v
		case "restart":
			s.RestartWith = &v
		case "cache":
			s.Cache = &v
		}
	}
}

func addIdentityAction(column string, always bool, opts any) *AlterTableAction {
	a := NewATAction(AlterTableAddIdentity)
	a.ColumnName = column
	a.Column.Name, a.Column.IdentityColumn, a.Column.IdentityAlways = column, true, always
	o, _ := opts.(*identityOpts)
	applyIdentityOpts(&a.Column, o)
	return a
}

// identityChange collects the options of ALTER COLUMN ... SET GENERATED / SET
// sequence_option / RESTART.
func identityChange(opts any) *IdentityChange {
	c := &IdentityChange{Sequence: &AlterSequenceStmt{}}
	for _, o := range asAnySlice(opts) {
		if g, ok := o.(string); ok {
			c.Conflict = c.Conflict || c.Generated != ""
			c.Generated = g
		}
	}
	applyAlterSeqOpts(c.Sequence, opts)
	return c
}

func altSeqRestart() altSeqOp { return func(s *AlterSequenceStmt) { s.Restart = true } }

func altSeqFlag(which string) altSeqOp {
	return func(s *AlterSequenceStmt) {
		switch which {
		case "cycle":
			s.Cycle = true
		case "nominvalue":
			s.NoMinValue = true
		case "nomaxvalue":
			s.NoMaxValue = true
		case "nocycle":
			s.NoCycle = true
		}
	}
}

func altSeqLogged(v string) altSeqOp {
	s := v
	return func(a *AlterSequenceStmt) { a.SetLogged = s }
}

// altSeqOwnedBy — `OWNED BY NONE` clears the owner, which is distinct from an
// absent clause, so it sets its own flag rather than storing an empty string.
func altSeqOwnedBy(owner string) altSeqOp {
	o := owner
	return func(s *AlterSequenceStmt) {
		if o == "" {
			s.ClearOwnedBy = true
			return
		}
		s.OwnedBy = o
	}
}

func applyAlterSeqOpts(st *AlterSequenceStmt, v any) {
	for _, raw := range asAnySlice(v) {
		if f, ok := raw.(altSeqOp); ok {
			f(st)
		}
	}
}

// enumPos carries ALTER TYPE ... ADD VALUE's optional BEFORE / AFTER anchor.
type enumPos struct {
	before string
	after  string
}

type alterTypeOp func(*AlterTypeStmt)

func altTypeAddValue(ifNotExists bool, label string, pos *enumPos) alterTypeOp {
	return func(a *AlterTypeStmt) {
		a.AddValue, a.IfNotExists = label, ifNotExists
		a.Before, a.After = pos.before, pos.after
	}
}

func altTypeRenameValue(old, new_ string) alterTypeOp {
	o, n := old, new_
	return func(a *AlterTypeStmt) { a.RenameOldValue, a.RenameNewValue = o, n }
}

func altTypeRenameTo(name string) alterTypeOp {
	n := name
	return func(a *AlterTypeStmt) { a.RenameTo = n }
}

// altTypeSetOptions is `ALTER TYPE name SET (key = value, ...)`; pairs is the
// flattened key/value list.
func altTypeSetOptions(pairs []string) alterTypeOp {
	opts := make(map[string]string, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		opts[pairs[i]] = pairs[i+1]
	}
	return func(a *AlterTypeStmt) { a.SetOptions = opts }
}

func altTypeOwner(name string) alterTypeOp {
	n := name
	return func(a *AlterTypeStmt) { a.NewOwner = n }
}

func altTypeAddAttr(name, typ, collation string) alterTypeOp {
	n, ty, c := name, typ, collation
	return func(a *AlterTypeStmt) {
		a.AddAttrName, a.AddAttrType, a.AddAttrCollation = n, ty, c
	}
}

// alterDomainOp builds the statement from the domain name, which the action
// rule does not have: the name is parsed before the action.
type alterDomainOp func(name string) *AlterDomainStmt

func altDomAction(action string) alterDomainOp {
	a := action
	return func(name string) *AlterDomainStmt {
		return NewAlterDomainStmt(0, name, a)
	}
}

func altDomDefault(e Expr) alterDomainOp {
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "setdefault")
		st.DefaultExpr = e
		return st
	}
}

// altDomAddCheck reuses the domain-CHECK reader: the same `VALUE IN (...)`
// special case and the same raw token join with VALUE upper-cased.
func altDomAddCheck(l yyLexer, cname string, openParen int, attrs any) alterDomainOp {
	expr, vals := domainCheckParts(l, openParen)
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "addconstraint")
		st.ConstraintName, st.CheckExpr, st.CheckInValues = cname, expr, vals
		if a, ok := attrs.(*constrAttrs); ok && a != nil {
			st.NotValid = a.notValid
		}
		return st
	}
}

func altDomDropConstraint(ifExists bool, cname string) alterDomainOp {
	ie, c := ifExists, cname
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "dropconstraint")
		st.ConstraintName, st.IfExists = c, ie
		return st
	}
}

func altDomRenameConstraint(old, new_ string) alterDomainOp {
	o, n := old, new_
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "renameconstraint")
		st.ConstraintName, st.NewConstraintName = o, n
		return st
	}
}

func altDomRenameTo(newName string) alterDomainOp {
	n := newName
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "rename")
		st.NewName = n
		return st
	}
}

func altDomOwner(owner string) alterDomainOp {
	o := owner
	return func(name string) *AlterDomainStmt {
		st := NewAlterDomainStmt(0, name, "owner")
		st.NewOwner = o
		return st
	}
}

// alterDomainAt re-stamps the statement with its real position: the action
// rule builds the node before the position is known and pos is unexported.
func alterDomainAt(pos int, st *AlterDomainStmt) Stmt {
	out := *st
	out.pos = pos
	return &out
}

// altTypeAttrCmds records the comma-separated attribute subcommand list and
// mirrors the first into the scalar fields, exactly as legacy's
// mirrorFirstAttrCmd does.
func altTypeAttrCmds(v any) alterTypeOp {
	cmds := asAnySlice(v)
	return func(a *AlterTypeStmt) {
		for _, raw := range cmds {
			if c, ok := raw.(AlterTypeAttrCmd); ok {
				a.AttrCmds = append(a.AttrCmds, c)
			}
		}
		MirrorFirstAttrCmd(a)
	}
}

// copyEndpoint carries COPY's sink or source until the statement rule folds it
// into the two AST fields.
type copyEndpoint struct {
	kind CopyEndpoint
	name string
}

// copyEndpointWord resolves the bare STDIN / STDOUT spellings. Legacy raises
// its own message when the word does not match the direction; the direction is
// not known here, so the check is left to the executor and only an outright
// unknown word is an error.
func copyEndpointWord(l yyLexer, word string, pos int) *copyEndpoint {
	switch strings.ToLower(word) {
	case "stdin":
		return &copyEndpoint{kind: CopyEndpointStdin}
	case "stdout":
		return &copyEndpoint{kind: CopyEndpointStdout}
	}
	if st, ok := l.(*lexerState); ok {
		st.raise("expected STDIN, STDOUT, PROGRAM, or filename (got "+word+")", false, pos)
	}
	return &copyEndpoint{}
}

func copyEndpointProgram(l yyLexer, word, name string, pos int) *copyEndpoint {
	if strings.EqualFold(word, "program") {
		return &copyEndpoint{kind: CopyEndpointProgram, name: name}
	}
	if st, ok := l.(*lexerState); ok {
		st.raise("expected STDIN, STDOUT, PROGRAM, or filename (got "+word+")", false, pos)
	}
	return &copyEndpoint{}
}

// strPairMap turns str_pair_list's "k=v" strings into the map an
// AlterTableAction.With holds. A bare name (no '=') maps to an empty value,
// which is how `WITH (security_barrier)` reaches the AST.
func strPairMap(kvs []string) map[string]string {
	out := map[string]string{}
	for _, kv := range kvs {
		parts := splitKV(kv)
		if len(parts) == 2 {
			out[strings.ToLower(parts[0])] = parts[1]
			continue
		}
		// A bare flag is `name = true` (ddl.go parseWithOptions), the same
		// convention applyCtWith uses; an empty string is not what legacy
		// stores and would compare unequal.
		out[strings.ToLower(kv)] = "true"
	}
	return out
}

// alterViewOp is one ALTER VIEW action, applied to the AlterTableStmt legacy
// builds for the statement.
type alterViewOp func(*AlterTableStmt)

// altViewAction takes the offset ddl.go records for the action — the column
// or new name, per kind. SET/RESET (reloptions) pass 0, which is what ddl.go
// leaves them at.
func altViewAction(pos int, kind AlterTableActionKind, fill func(*AlterTableAction)) alterViewOp {
	return func(st *AlterTableStmt) {
		a := NewATActionAt(kind, pos)
		if fill != nil {
			fill(a)
		}
		st.Actions = append(st.Actions, *a)
	}
}

func altViewRenameTo(pos int, name string) alterViewOp {
	n := name
	return altViewAction(pos, AlterTableRenameTable, func(a *AlterTableAction) { a.NewName = n })
}

func altViewRenameCol(pos int, old, new_ string) alterViewOp {
	o, n := old, new_
	return altViewAction(pos, AlterTableRenameColumn, func(a *AlterTableAction) {
		a.OldColumnName, a.NewName = o, n
	})
}

// altViewOwner — OwnerTo lives on the STATEMENT, not on an action, and the
// three self-referential role spellings collapse to the "current_user"
// sentinel (alter_fn_owner has already done that mapping).
func altViewOwner(owner string) alterViewOp {
	o := owner
	return func(st *AlterTableStmt) { st.OwnerTo = o }
}

func altViewSetSchema(name string) alterViewOp {
	n := name
	return func(st *AlterTableStmt) { st.SetSchema = n }
}

func altViewReloptions(kvs []string, reset bool) alterViewOp {
	const pos = 0 // ddl.go leaves SET/RESET (reloptions) at zero
	opts := strPairMap(kvs)
	kind := AlterTableSetReloptions
	if reset {
		kind = AlterTableResetReloptions
	}
	return altViewAction(pos, kind, func(a *AlterTableAction) { a.With = opts })
}

func altViewSetDefault(pos int, col string, e Expr) alterViewOp {
	c := col
	return altViewAction(pos, AlterTableSetDefault, func(a *AlterTableAction) {
		a.ColumnName, a.DefaultExpr = c, e
	})
}

func altViewDropDefault(pos int, col string) alterViewOp {
	c := col
	return altViewAction(pos, AlterTableDropDefault, func(a *AlterTableAction) { a.ColumnName = c })
}

func altTypeRenameAttr(old, new_ string) alterTypeOp {
	o, n := old, new_
	return func(a *AlterTypeStmt) { a.RenameAttrOld, a.RenameAttrNew = o, n }
}

// applyOfElements folds a typed table's element list onto the statement. A
// typed table takes `col WITH OPTIONS ...` entries and TABLE CONSTRAINTS, and
// nothing else — its columns come from the type — so this handles the
// constraint kinds and leaves the column-definition ones to the ordinary
// CREATE TABLE path. The field choices mirror that path exactly: a NAMED
// primary key or unique goes to NamedConstraints, a named CHECK to
// TableNamedChecks, and an anonymous CHECK to the parallel slices.
func applyOfElements(ct *CreateTableStmt, v any) {
	elems, _ := v.([]*tableElem)
	for _, e := range elems {
		if e == nil {
			continue
		}
		// Independent ifs, not a switch: the CREATE TABLE element loop is a
		// sequence too, and a NAMED primary key populates BOTH the named list
		// and PrimaryKey.
		if e.ofCol != nil {
			ct.OfTypeColumnOptions = append(ct.OfTypeColumnOptions, *e.ofCol)
		}
		if e.pk != nil {
			ct.PrimaryKey = e.pk
		}
		if e.namedPk != nil {
			ct.NamedConstraints = append(ct.NamedConstraints, *e.namedPk)
		}
		if e.namedUq != nil {
			ct.NamedConstraints = append(ct.NamedConstraints, *e.namedUq)
		}
		for _, u := range e.uq {
			// The five unique lists are PARALLEL: every entry needs a slot in
			// each of them.
			def, initDef := false, false
			if e.uqAttrs != nil {
				def, initDef = e.uqAttrs.deferrable, e.uqAttrs.initiallyDeferred
			}
			ct.TableUniques = append(ct.TableUniques, u)
			ct.TableUniqueIncludes = append(ct.TableUniqueIncludes, e.uqIncl)
			ct.TableUniqueNullsNotDistinct = append(ct.TableUniqueNullsNotDistinct, e.uqNND)
			ct.TableUniqueDeferrable = append(ct.TableUniqueDeferrable, def)
			ct.TableUniqueInitiallyDeferred = append(ct.TableUniqueInitiallyDeferred, initDef)
		}
		if e.fkDef != nil {
			ct.TableForeignKeys = append(ct.TableForeignKeys, *e.fkDef)
		}
		if e.check != "" {
			if e.checkName != "" {
				ct.TableNamedChecks = append(ct.TableNamedChecks,
					PartitionCheckConstraint{Name: e.checkName, Expr: e.check, NoInherit: e.checkNoInh, NotEnforced: e.checkNotEnf})
			} else {
				ct.TableChecks = append(ct.TableChecks, e.check)
				ct.TableCheckNoInherit = append(ct.TableCheckNoInherit, e.checkNoInh)
				ct.TableCheckNotEnforced = append(ct.TableCheckNotEnforced, e.checkNotEnf)
			}
		}
	}
}


// subscriptAfter marks a subscript whose base is a parenthesized expression
// — the token just before its `[` is `)` — so `(a[1])[2]` stays two
// separate subscripts while `a[1][2]` folds into one multi-index fetch
// downstream (PG: one SubscriptingRef per indirection list). Only a
// subscript base matters: a parenthesized scalar subscripted once is a
// single subscript either way. M0149-0001h1a78e.
func subscriptAfter(l yyLexer, e *ArraySubscriptExpr, bracketPos int) *ArraySubscriptExpr {
	if _, ok := e.Base.(*ArraySubscriptExpr); !ok {
		return e
	}
	st, ok := l.(*lexerState)
	if !ok {
		return e
	}
	for i, t := range st.toks {
		if t.Pos == bracketPos {
			if i > 0 && st.toks[i-1].Kind == TokenSymbol && st.toks[i-1].Value == ")" {
				e.BaseParenthesized = true
			}
			break
		}
	}
	return e
}

// isQuotedIdentAt reports whether the token at byte position pos was written
// as a quoted identifier. A quoted type name is a USER type: `"float"` must
// not take the float4/float8 normalisation and `"char"` must not take the
// implicit length of 1 (ddl.go guards both with `first.Kind != TokenQuotedIdent`).
func isQuotedIdentAt(l yyLexer, pos int) bool {
	st, ok := l.(*lexerState)
	if !ok {
		return false
	}
	for _, t := range st.toks {
		if t.Pos == pos {
			return t.Kind == TokenQuotedIdent
		}
	}
	return false
}

// roleSetStmt builds `SET [LOCAL] ROLE x`. `SET ROLE DEFAULT` is the reset
// form: legacy records Default=true with an EMPTY value, exactly as the
// generic `SET x = DEFAULT` path does.
func roleSetStmt(local bool, v string, isDefault bool) Stmt {
	if isDefault {
		return NewSetStmt(0, local, "role", "", true)
	}
	return NewSetStmt(0, local, "role", v, false)
}

// castTo builds a CAST target the way legacy's cast path does: `float` and
// `float(p)` collapse into float4/float8 (array suffix preserved), a bare
// char/character takes the implicit length of 1 — and a QUOTED name takes
// NEITHER, because it denotes a user type.
// castTo takes castPos — the offset of the CAST-introducing token (`::` or
// the CAST keyword), which is where select.go anchors the node — separately
// from pos, the TYPE name's offset used for the quoted-identifier probe.
// Using operand.Pos() put the caret under the value being cast instead.
func castTo(l yyLexer, operand Expr, ct castType, extra []int64, pos, castPos int) Expr {
	name, args := ct.name, ct.args
	if len(extra) > 0 {
		args = extra
	}
	quoted := isQuotedIdentAt(l, pos)
	if ct.schema == "" && !quoted {
		name, args = floatNormalized(l, name, args)
	}
	rejectOneByteCharTypmod(l, quoted, ct.schema, name, args, pos)
	if !quoted && ct.schema == "" {
		// Only the CHAR keyword is bpchar (gram.y CharacterWithoutLength);
		// a qualified name — pg_catalog.char, pg_catalog."char" — is a
		// GenericType lookup of pg_type "char" (M0149-0001h1a37).
		args = typmodsFor(name, args, len(args))
	}
	ce := NewCastExpr(castPos, operand, ObjectName{Schema: ct.schema, Name: name}, args)
	ce.typePos = pos
	return ce
}

// partBoundValues turns the bare words MINVALUE and MAXVALUE in a range
// partition bound into the sentinel node legacy builds for them. Both are
// UNRESERVED, so a grammar rule for them is reduce/reduce-ambiguous with
// unreserved_keyword -> ColId -> a_expr (4 conflicts, measured); recognising
// them after the fact costs nothing and is just as precise, because the only
// other reading — a column actually named minvalue — is not legal in a bound
// anyway. A QUOTED "minvalue" is left alone: quoting is what upstream uses to
// name such a column, and the token carries that distinction.
func partBoundValues(l yyLexer, exprs []Expr) []Expr {
	for i, e := range exprs {
		cr, ok := e.(*ColumnRef)
		if !ok || cr.Schema != "" || cr.Table != "" {
			continue
		}
		isMax := strings.EqualFold(cr.Column, "maxvalue")
		if !isMax && !strings.EqualFold(cr.Column, "minvalue") {
			continue
		}
		if isQuotedIdentAt(l, cr.Pos()) {
			continue
		}
		exprs[i] = NewPartitionRangeBoundKeyword(cr.Pos(), isMax)
	}
	return exprs
}

// elemsDefineColumn reports whether the element list defines a column of this
// name. A standalone `NOT NULL <col>` item is a column ENTRY when the column
// has no definition of its own, and merely an attribute of one when it does.
func elemsDefineColumn(elems []*tableElem, name string) bool {
	for _, e := range elems {
		if e != nil && e.col != nil && strings.EqualFold(e.col.name, name) {
			return true
		}
	}
	return false
}

// substringCall builds SUBSTRING(...). The three-argument SQL:1999 spelling
// `SUBSTRING(str FROM pattern FOR escape)` means the SIMILAR form when BOTH
// trailing operands are string-or-NULL literals — PG disambiguates it from
// `FROM start FOR count` by overload resolution at plan time, which goopg has
// no machinery for, so legacy constant-folds it and so does this.
func substringCall(l yyLexer, pos int, args []Expr) Expr {
	if len(args) == 3 {
		if _, _, ok1 := literalValue(args[1]); ok1 {
			if _, _, ok2 := literalValue(args[2]); ok2 {
				return substringSimilar(l, pos, args[0], args[1], args[2])
			}
		}
	}
	return specialFormCall(pos, "substring", args)
}

// topLevelSelect reproduces the one asymmetry in select.go's / dml.go's
// query positions: a query parsed as a NESTED one keeps its leading keyword's
// offset, but the plain TOP-LEVEL statement carries zero. The WITH form is
// not plain — `WITH c AS (...) SELECT 1` goes through parseSelectWithCTE,
// which does stamp it (and the same holds for INSERT/UPDATE/DELETE) — so only
// a top-level query with NO with-clause is zeroed. The grammar has one rule
// for every position a query can appear in, so the distinction has to be
// applied here, where "top level" is known.
func topLevelSelect(st Stmt) Stmt {
	switch v := st.(type) {
	case *SelectStmt:
		if v.With == nil {
			v.pos = 0
		}
	case *InsertStmt:
		if v.With == nil {
			v.pos = 0
		}
	case *UpdateStmt:
		if v.With == nil {
			v.pos = 0
		}
	case *DeleteStmt:
		if v.With == nil {
			v.pos = 0
		}
	}
	return st
}

// windowAt stamps an inline window specification with the OVER keyword's
// offset, which is where select.go anchors it. opt_window_spec reduces before
// OVER is on the stack, so the position has to be applied by the caller.
func windowAt(v any, pos int) *WindowDef {
	wd, _ := v.(*WindowDef)
	if wd != nil {
		wd.pos = pos
	}
	return wd
}

// arbiterAt stamps an ON CONFLICT arbiter with the offset dml.go records —
// the opening paren of the column list, or the ON of `ON CONSTRAINT`.
func arbiterAt(t *OnConflictTarget, pos int) *OnConflictTarget {
	if t != nil {
		t.pos = pos
	}
	return t
}

// scopePartitionByPos reproduces ddl.go's split: a PARTITION BY clause that
// SUB-partitions a `PARTITION OF` child carries the PARTITION keyword's
// offset, while a top-level `CREATE TABLE … PARTITION BY` carries zero. One
// grammar rule serves both, so the distinction is applied here, where the
// PartitionOf clause is visible — the same shape as topLevelSelect.
func scopePartitionByPos(ct *CreateTableStmt) {
	if ct.PartitionBy != nil && ct.PartitionOf == nil {
		ct.PartitionBy.pos = 0
	}
}

// mergeWhenAt re-anchors a MERGE WHEN clause at the WHEN keyword; merge_match
// reduces before WHEN is on the stack.
func mergeWhenAt(v any, pos int) *MergeWhenClause {
	c, _ := v.(*MergeWhenClause)
	if c != nil {
		c.pos = pos
	}
	return c
}

// reindexOpts carries REINDEX's parenthesised option list (VERBOSE,
// TABLESPACE name) through the grammar. M0095-0004n4.
type reindexOpts struct {
	verbose    bool
	tablespace string
}

// mergeReindexOpts folds one more option into the list; a later TABLESPACE
// replaces an earlier one, as ExecReindex's option loop does.
func mergeReindexOpts(a, b *reindexOpts) *reindexOpts {
	out := *a
	if b.verbose {
		out.verbose = true
	}
	if b.tablespace != "" {
		out.tablespace = b.tablespace
	}
	return &out
}

// lockedRel is a name behind FOR UPDATE OF.
func lockedRel(n qname) RangeVar {
	last := len(n.parts) - 1
	return RangeVar{pos: n.pos, Schema: strings.Join(n.parts[:last], "."), Name: n.parts[last]}
}

func asRangeVars(v any) []RangeVar {
	rvs, _ := v.([]RangeVar)
	return rvs
}

// isBareValues is the opposite of transformInsertStmt's isGeneralSelect.
func isBareValues(s *SelectStmt) bool {
	return s != nil && len(s.ValuesRows) > 0 && len(s.OrderBy) == 0 && s.Limit == nil && s.Offset == nil &&
		len(s.Locking) == 0 && s.With == nil && s.SetOp == nil && s.SetOpOperand == nil
}
