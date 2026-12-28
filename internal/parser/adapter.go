package parser

import (
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/utils/misc"
)

// This file adapts the existing hand-written lexer's token stream
// (Token slices — see internal/Lex and the dispatch splitter)
// to the goyacc yyLexer interface.
//
// Design notes (docs/design/not_ralph/01-architecture.md §4, 02 §4-§6):
//
//   - Keyword terminals are resolved by TERMINAL NAME against the generated
//     parser's yyToknames at init time; keywords_gen.go stores names, never
//     numbers, so grammar regenerations cannot skew the two.
//   - Single-character symbol terminals (';' '(' ',' ...) get SEQUENTIAL
//     numbers in goyacc — NOT their ASCII codes (verified empirically,
//     2026-08-25) — so they are resolved through the same name table by
//     normalizing yyToknames entries of the form "'c'".
//   - Named operator terminals (TYPECAST etc.) exist because scan.l emits
//     them distinctly while our legacy lexer folds them into generic
//     operator strings; splitByName restores the distinction (05-risks #11).
//   - Syntax errors surface as *SyntaxError carrying the ABSOLUTE
//     byte position of the offending token, preserving the wire-level
//     ErrorResponse Position contract (01-architecture §6).

// lexerState implements the goyacc yyLexer interface over a pre-split token
// subslice. Absolute byte positions are preserved end to end.
type lexerState struct {
	src       string // original SQL text (ParseOneSrc); "" = span capture off
	spanStart int
	toks []Token // this statement's tokens (absolute Pos)
	i    int            // next raw index into toks

	out []Stmt       // filled by the start production
	err *SyntaxError // first error wins

	lastText string // original-case source text, for error wording
	prevText string // text of the token before lastText
	lastPos  int    // absolute Pos of last returned token
	fragEnd  int    // exclusive end offset of fragment's last real token; trailing ';' excluded
	endMark  int    // optional explicit span end (>=0); set by with_data_kw
	genSpanEnd int  // span end for a generated-column expression: the ')' position

	// intoFor maps a simple_select's SelectStmt to the `SELECT ... INTO name`
	// target recorded for it. Keyed by POINTER rather than kept in a single
	// slot because the INTO clause is parsed BEFORE the FROM list, so an outer
	// select's target is already recorded when an inner subquery reduces.
	intoFor map[*SelectStmt]*intoTarget
	// policySQL is the source text of a CREATE POLICY's USING and WITH CHECK
	// expressions. M0149-0122.
	policySQL [2]string
	// whenSQL is the source text of a CREATE TRIGGER's WHEN condition.
	whenSQL string
	prevPos  int    // absolute Pos of the token before that (mid-rule pos capture)

	// base_yylex one-token pushback (base_yylex.go)
	pushed  bool
	pushedR lexResult
}

// applyNulls applies an opt_nulls_order marker ("f"/"l") to a SortBy value
// stored in the union (NullsFirst nil = default).
func (l *lexerState) applyNulls(sb SortBy, marker string) {
	switch marker {
	case "f":
		v := true
		sb.NullsFirst = &v
	case "l":
		v := false
		sb.NullsFirst = &v
	}
}

// lastConsumedPos is the byte offset of the most recently CONSUMED-but-one
// token — used by grammar mid-rule helpers like select_pos, which run right
// after the keyword whose position they need.
func (l *lexerState) lastConsumedPos() int { return l.prevPos }

// markSpanStart records where a raw-span capture begins (next token pos).
func (l *lexerState) markSpanStart() { l.spanStart = l.peek().pos }

// spanText returns src[spanStart:end-of-last-consumed-token], trimmed like
// legacy captureSrcSpan. Empty when src was unavailable.
func (l *lexerState) spanText() string {
	end := l.lastPos + len(l.lastText)
	if l.src == "" || l.spanStart < 0 || end < l.spanStart || end > len(l.src) {
		return ""
	}
	return strings.TrimSpace(l.src[l.spanStart:end])
}

// spanTextCloseParen captures a raw span whose body is immediately followed
// by the ')' the rule has already shifted (CHECK (expr), and any future
// parenthesised body). spanText() would run to the END of that ')' and
// return "a > 0)"; the ')' START is the body's exclusive end. Verified
// against the legacy captureSrcSpan output for column- and table-level
// CHECK in TestCheckConstraintSpanParity.
func (l *lexerState) spanTextCloseParen() string { return l.spanTextUpTo(l.lastPos) }

// spanEnd returns endMark when set, else fragEnd (covers stmts with a
// trailing optional clause that must stay out of the captured span).
func (l *lexerState) spanEnd() int {
	if l.endMark >= 0 {
		return l.endMark
	}
	return l.fragEnd
}

// spanTextUpTo captures src[spanStart:end] trimmed like legacy captureSrcSpan;
// end is an exclusive byte offset (e.g. the lookahead token's position).
func (l *lexerState) spanTextUpTo(end int) string {
	if l.src == "" || l.spanStart < 0 || end < l.spanStart || end > len(l.src) {
		return ""
	}
	return strings.TrimSpace(l.src[l.spanStart:end])
}

// notePolicySQL keeps src[start:end], a policy expression without its
// parentheses, for takePolicySQL.
func (l *lexerState) notePolicySQL(i, start, end int) {
	if start >= 0 && start <= end && end <= len(l.src) {
		l.policySQL[i] = strings.TrimSpace(l.src[start:end])
	}
}

// takePolicySQL returns the USING and WITH CHECK texts and forgets them.
func (l *lexerState) takePolicySQL() (using, check string) {
	using, check = l.policySQL[0], l.policySQL[1]
	l.policySQL = [2]string{}
	return using, check
}

func (l *lexerState) noteTriggerWhen(start, end int) {
	if start >= 0 && start <= end && end <= len(l.src) {
		l.whenSQL = strings.TrimSpace(l.src[start:end])
	}
}

// withTriggerWhen puts the text of noteTriggerWhen into the statement.
func (l *lexerState) withTriggerWhen(s Stmt) Stmt {
	if t, ok := s.(*CreateTriggerStmt); ok {
		t.WhenSQL = l.whenSQL
	}
	l.whenSQL = ""
	return s
}

// lexResult is one mapped terminal plus its semantic values and position.
type lexResult struct {
	term int
	str  string
	ival int
	pos  int
	text string // original-case source text
}

// ParseOne parses ONE statement's token subslice through the generated LALR
// grammar. toks must carry absolute byte positions (the dispatch splitter
// guarantees this); baseOffset documents the slice origin and is currently
// redundant because positions are already absolute.
// ParseOneSrc parses one fragment with the ORIGINAL SQL text available for
// raw-span capture (CHECK constraint bodies etc.).
func ParseOneSrc(src string, toks []Token) ([]Stmt, error) {
	if short, rows := cutParamRows(toks); rows != nil {
		if stmts, err := parseTokens(src, short); err != nil {
			return nil, err
		} else if addParamRows(stmts, rows) {
			return stmts, nil
		}
	}
	return parseTokens(src, toks)
}

func parseTokens(src string, toks []Token) ([]Stmt, error) {
	l := &lexerState{toks: toks, src: src}
	l.lastPos = eofPos(toks)
	l.fragEnd = fragEndPos(src, toks)
	l.endMark = -1
	if parsePooled(l) != 0 {
		if l.err != nil {
			return nil, l.err
		}
		return nil, &SyntaxError{Message: "syntax error", Raw: true}
	}
	checkTreeDepth(l)
	return l.out, l.errAsError()
}

func ParseOne(toks []Token, baseOffset int) ([]Stmt, error) {
	_ = baseOffset
	l := &lexerState{toks: toks}
	l.lastPos = eofPos(toks)
	l.endMark = -1
	if parsePooled(l) != 0 {
		if l.err != nil {
			return nil, l.err
		}
		return nil, &SyntaxError{Message: "syntax error", Raw: true}
	}
	checkTreeDepth(l)
	return l.out, l.errAsError()
}

func (l *lexerState) errAsError() error {
	// A SELECT ... INTO that never reached a top-level SELECT is an INTO in a
	// context legacy forbids (a cursor, a subquery, an INSERT source): intoWrap
	// removes the entry when it turns the query into a CreateTableStmt, so
	// anything left over has to be rejected here rather than silently dropped.
	if l.err == nil {
		if e := strayIntoLeft(l); e != nil {
			l.err = e
		}
	}
	if l.err != nil {
		return l.err
	}
	return nil
}

// fragEndPos returns the exclusive end offset of the fragment's last real
// token (a trailing ';' contributes its START, so the span excludes it).
//
// Prefer a delimiter's POSITION over the last token's Pos+len(Value): Value is
// the DECODED text, so a trailing quoted literal ('64MB' -> Value "64MB") or
// quoted identifier under-counts by its quotes and truncates the span. Both
// delimiters are exact: the lexer appends an EOF token whose Pos is the end of
// input, and a fragment that ends at ';' has the ';' Pos.
func fragEndPos(src string, toks []Token) int {
	eof := -1
	for i := len(toks) - 1; i >= 0; i-- {
		t := toks[i]
		if t.Kind == TokenEOF {
			eof = t.Pos // end of input; only whitespace can follow the last token
			continue
		}
		if t.Value == ";" {
			return t.Pos // trailing ';' is excluded from the span
		}
		if eof >= 0 {
			return eof // exact, and quote-safe (TrimSpace drops the gap)
		}
		return t.Pos + len(t.Value) // no delimiter available: best effort
	}
	return len(src)
}

// setValueAtoms reconstructs a SET statement's value the way legacy does.
//
// This is NOT a raw source span: internal/parser/parseSetValueAtoms
// (parser.go:3056) walks the value tokens and joins their DECODED text with
// ", ". So `SET work_mem = '64MB'` yields `64MB` — quotes stripped — while
// `SET search_path TO public, pg_catalog` yields the two atoms rejoined. A
// source span matches only by accident, whenever the input already has single
// spaces and no quotes.
//
// Scanning the token slice also sidesteps the mid-rule markSpanStart() this
// rule used to use, which is not lookahead-stable: in `SET name = value` the
// parser has already consumed the first value token to decide the set_eq_to
// reduce, so peek() pointed one token PAST the value — `SET x = 1` captured ""
// (peek was EOF) and `SET search_path TO public, pg_catalog` captured
// ", pg_catalog". Every routed SET was therefore storing a wrong value.
//
// The GUC name is a ColId and can be neither '=' nor TO, so the first
// occurrence of either is always the separator.
// setValueIsDefault reports whether a SET statement's value is the bare
// DEFAULT keyword (as opposed to the string literal 'default', which legacy
// keeps as a value). Only the token KIND separates them, which is why this
// cannot be a grammar alternative without a reduce/reduce against the
// permissive value list.
func (l *lexerState) setValueIsDefault() bool {
	i := l.setValueStart()
	if i < 0 || i >= len(l.toks) {
		return false
	}
	t := l.toks[i]
	if t.Kind != TokenKeyword && t.Kind != TokenIdent {
		return false
	}
	if !strings.EqualFold(t.Value, "default") {
		return false
	}
	// must be the ONLY value token
	for j := i + 1; j < len(l.toks); j++ {
		if l.toks[j].Kind != TokenEOF && l.toks[j].Value != ";" {
			return false
		}
	}
	return true
}

// setValueStart returns the index of the first value token (after '=' / TO),
// or -1. The GUC name is a ColId and can be neither, so the first occurrence
// of either is always the separator.
func (l *lexerState) setValueStart() int {
	for i, t := range l.toks {
		if t.Kind == TokenOperator && t.Value == "=" {
			return i + 1
		}
		if (t.Kind == TokenKeyword || t.Kind == TokenIdent) && strings.EqualFold(t.Value, "to") {
			return i + 1
		}
	}
	return -1
}

func (l *lexerState) setValueAtoms() string {
	if l.setValueIsDefault() {
		return "" // legacy records Default=true and leaves Value empty
	}
	i := l.setValueStart() - 1
	if i < 0 {
		return ""
	}
	var atoms []string
	for i++; i < len(l.toks); i++ {
		t := l.toks[i]
		switch t.Kind {
		case TokenIntLit, TokenNumericLit, TokenStringLit,
			TokenIdent, TokenQuotedIdent, TokenKeyword:
			atoms = append(atoms, t.Value)
		case TokenOperator:
			// Leading minus on a numeric value (legacy parser.go:3075-3085).
			if t.Value == "-" && i+1 < len(l.toks) {
				n := l.toks[i+1]
				if n.Kind == TokenIntLit || n.Kind == TokenNumericLit {
					atoms = append(atoms, "-"+n.Value)
					i++
					continue
				}
			}
			return strings.Join(atoms, ", ")
		case TokenSymbol:
			if t.Value == "," {
				continue
			}
			return strings.Join(atoms, ", ")
		default:
			return strings.Join(atoms, ", ")
		}
	}
	return strings.Join(atoms, ", ")
}

// setValueArgs is setValueAtoms' typed counterpart: the value list as
// gram.y var_list elements, for flattening with the variable's flags
// (misc.FlattenSetArgs). nil for the bare DEFAULT spelling.
func (l *lexerState) setValueArgs() []misc.SetArg {
	if l.setValueIsDefault() {
		return nil
	}
	i := l.setValueStart()
	if i < 0 {
		return nil
	}
	args, _, _ := scanSetArgs(l.toks, i)
	return args
}

// setArgsAt is setValueArgs for a value list that starts at byte position
// pos — the function SET clause, whose statement holds other '=' / TO tokens
// before it.
func setArgsAt(yylex yyLexer, pos int) []misc.SetArg {
	st, ok := yylex.(*lexerState)
	if !ok {
		return nil
	}
	for i, t := range st.toks {
		if t.Pos == pos {
			args, _, _ := scanSetArgs(st.toks, i)
			return args
		}
	}
	return nil
}

func eofPos(toks []Token) int {
	if n := len(toks); n > 0 {
		last := toks[n-1]
		return last.Pos + len(last.Value)
	}
	return 0
}

// Lex implements yyLexer. It applies the base_yylex lookahead substitutions
// (base_yylex.go) on top of the raw token mapping.
func (l *lexerState) Lex(lval *yySymType) int {
	res := l.next()
	l.prevPos = l.lastPos
	l.prevText = l.lastText
	lval.str = res.str
	lval.ival = res.ival
	lval.p = res.pos
	l.lastText = res.text
	l.lastPos = res.pos
	if res.term <= 0 {
		l.lastText = ""
	}
	return res.term
}

// knownTypeNames maps bare identifiers that act as typed-literal prefixes
// (gram.y Typename 'string') to their canonical type name. When followed by
// SCONST, the identifier is consumed as part of the literal.
var knownTypeNames = map[string]string{
	"date":      "date",
	"time":      "time",
	"timestamp": "timestamp",
	// gram.y allows ANY Typename before a string literal (`text 'x'`,
	// `json '{}'`). This list is deliberately EXACTLY legacy's accepted set
	// (measured, not guessed): widening it would make the routed parser accept
	// statements the pre-migration parser rejected, which is a behaviour change
	// even though PostgreSQL itself allows them. legacy additionally rejects
	// jsonpath, uuid, bytea, money, inet, cidr, macaddr, macaddr8, xml,
	// tsvector, tsquery and varbit — see TODO.md.
	"text": "text", "varchar": "varchar", "bpchar": "bpchar",
	"bool": "bool", "boolean": "boolean",
	"json": "json", "jsonb": "jsonb",
	"numeric": "numeric", "int2": "int2", "int4": "int4", "int8": "int8",
	"float4": "float4", "float8": "float8", "oid": "oid", "name": "name",
	"point": "point", "line": "line", "lseg": "lseg", "box": "box",
	"path": "path", "polygon": "polygon", "circle": "circle",
	"pg_lsn": "pg_lsn", "timestamptz": "timestamptz", "timetz": "timetz",
	// Keyword-tokenised names legacy also accepts as typed-literal prefixes.
	// Measured against legacy 2026-08-27 — it takes exactly these six and
	// still REJECTS character, nchar, bit, int, float, double precision and
	// national character, which therefore stay out.
	"char": "char", "decimal": "decimal", "integer": "integer",
	"smallint": "smallint", "bigint": "bigint", "real": "real",
	// Snapshot types (txid.sql / xid.sql); legacy accepts both as prefixes.
	"txid_snapshot": "txid_snapshot", "pg_snapshot": "pg_snapshot",
}

// scanSelfChars is scan.l's {self} set verbatim
// (postgres/src/backend/parser/scan.l:366). Any OTHER single-character
// operator is part of {op_chars} and reaches the grammar as Op, exactly as
// upstream does.
const scanSelfChars = `,()[].;:+-*/%^<>=`

// next returns the next terminal after base_yylex substitution.
func (l *lexerState) next() lexResult {
	if l.pushed {
		l.pushed = false
		return l.pushedR
	}
	cur := l.raw()
	if l.columnTypeRef(cur) {
		cur.term = termIDENT
	}

	// Typed-literal normalization: IDENT(type-name) + SCONST → TYPEDLIT
	// (synthetic terminal; type rides in str). Mirrors legacy TypedStringLit.
	// time/timestamp/interval are kwlist COL_NAME keywords (TIME/TIMESTAMP/
	// INTERVAL terminals); date is a plain IDENT. Match on text either way.
	lower := strings.ToLower(cur.str)
	if cur.term > 0 && l.i > 0 && l.i <= len(l.toks) && l.toks[l.i-1].Kind == TokenQuotedIdent {
		lower = l.toks[l.i-1].Value // "Date" is not date
	} else if lower == "dec" {
		lower = "decimal"
	}
	// gram.y's other typed-literal forms (AexprConst: ConstTypename Sconst,
	// func_name Sconst, func_name '(' func_arg_list ')' Sconst): a type with
	// modifiers, a pg_catalog-qualified type, DOUBLE PRECISION, and the types
	// below. They become a cast of the string (typedLitExpr).
	if cur.term > 0 {
		if spec, strVal, strPos, ok := l.peekTypedLitForm(lower); ok {
			return lexResult{term: termTYPEDLIT, str: spec + "\x1f" + strVal, pos: cur.pos, ival: strPos, text: cur.text}
		}
	}
	if _, isKw := knownTypeNames[lower]; isKw {
		// Match on TEXT, not on a fixed terminal set: most type names are
		// col_name_keywords with terminals of their own (TEXT_P, JSON, ...),
		// so an IDENT/TIME/TIMESTAMP-only check folded `date '...'` but not
		// `text '...'` or `json '...'`. The SCONST lookahead is what makes this
		// unambiguous — no valid statement has a column reference or alias
		// immediately followed by a string literal.
		if cur.term > 0 {
			if nxt := l.peek(); nxt.term == termSCONST {
				l.i++ // consume the SCONST too
				// Fold to one synthetic terminal so c_expr can build a
				// TypedStringLit (legacy parity) instead of a bare string —
				// `date 'X' + interval 'Y'` needs the type for + resolution.
				return lexResult{term: termTYPEDLIT, str: knownTypeNames[lower] + "\x1f" + nxt.str, pos: cur.pos, ival: nxt.pos, text: cur.text + " " + nxt.text}
			}
		}
	}

	// CHECK ( ... ) -> CHECKBODY. Legacy's parseCheckExpr never parses the
	// body — it collects the tokens up to the matching ')' and stores their
	// join — so `CHECK ((y).a > 0)` is legal there while a_expr would reject
	// it. The fold makes the grammar do the same: the body is opaque, the
	// terminal carries both paren positions, and the rule joins the tokens
	// between them. `WITH CHECK OPTION` is untouched (no '(' follows).
	if cur.term == termCHECK && cur.term > 0 && !l.checkFollowsWith() {
		if nxt := l.peek(); nxt.term == int('(') {
			depth := 0
			for j := l.i; j < len(l.toks); j++ {
				tk := l.toks[j]
				if tk.Kind != TokenSymbol {
					continue
				}
				if tk.Value == "(" {
					depth++
				} else if tk.Value == ")" {
					depth--
					if depth == 0 {
						l.i = j + 1
						return lexResult{term: termCHECKBODY, pos: nxt.pos, ival: tk.Pos, text: "check"}
					}
				}
			}
		}
	}

	if rule, ok := substFor(cur.term); ok {
		if rule.followers[l.peek().term] {
			cur.term = rule.subst
		}
	}
	return cur
}

// checkFollowsWith reports whether the CHECK just consumed was preceded by
// WITH. `WITH CHECK (expr)` is CREATE POLICY's row filter and its body is a
// real expression, not the opaque token join a constraint's CHECK body is — so
// the fold must not swallow it. (`WITH CHECK OPTION` needs no guard: no paren
// follows it, which is what the fold keys on.)
func (l *lexerState) checkFollowsWith() bool {
	// l.i - 1 is the CHECK itself: it has already been consumed.
	if l.i < 2 {
		return false
	}
	p := l.toks[l.i-2]
	return (p.Kind == TokenKeyword || p.Kind == TokenIdent) &&
		strings.EqualFold(p.Value, "with")
}

// columnTypeRef reports a table of `table.column%TYPE` named by an unreserved keyword,
// which the grammar would take for an attribute of the function.
func (l *lexerState) columnTypeRef(cur lexResult) bool {
	if cur.term <= 0 || cur.term == termIDENT || l.i >= len(l.toks) || l.toks[l.i].Value != "." || sqlkeywords.IsReservedForQuoting(cur.str) {
		return false
	}
	i := l.i
	for i+1 < len(l.toks) && l.toks[i].Kind == TokenSymbol && l.toks[i].Value == "." {
		i += 2
	}
	return i+1 < len(l.toks) && l.toks[i].Value == "%" && l.toks[i].Kind != TokenStringLit && strings.EqualFold(l.toks[i+1].Value, "type")
}

// castLitTypes are type names that make a typed literal beyond knownTypeNames.
// Such a literal is a cast of the string, so the type's own input function
// and error position apply.
var castLitTypes = map[string]bool{
	"uuid": true, "inet": true, "cidr": true, "macaddr": true, "macaddr8": true,
	"money": true, "bytea": true, "bit": true, "varbit": true, "xml": true,
	"tsvector": true, "tsquery": true, "jsonpath": true, "int": true, "float": true,
	"character": true, "regclass": true, "regproc": true, "regprocedure": true,
	"regoper": true, "regoperator": true, "regtype": true, "regnamespace": true,
	"regrole": true, "regconfig": true, "regdictionary": true, "regcollation": true,
	"xid": true, "xid8": true, "cid": true, "int2vector": true, "oidvector": true,
	// tid is left out for now: brin.sql loops until `curtid > tid '(2, 0)'`,
	// and INSERT ... RETURNING ctid yields NULL here (M0149-0001h1a84), so
	// accepting the literal turns a syntax error into a loop without end.
}

// typmodLitTypes take modifiers before the string: `numeric(5,2) '3.14159'`.
var typmodLitTypes = map[string]bool{
	"numeric": true, "decimal": true, "time": true, "timetz": true, "timestamp": true,
	"timestamptz": true, "bit": true, "varbit": true, "float": true, "character": true,
	"char": true, "bpchar": true, "varchar": true, "nchar": true,
}

// peekTypmodLit matches `name ( n [, m] ) 'x'` with the names of several words, whose
// other words may follow the modifiers.
func (l *lexerState) peekTypmodLit(lower string) (spec, val string, pos int, ok bool) {
	i := l.i
	word := func(words ...string) bool {
		for k, w := range words {
			if i+k >= len(l.toks) || l.toks[i+k].Kind != TokenIdent && l.toks[i+k].Kind != TokenKeyword || !strings.EqualFold(l.toks[i+k].Value, w) {
				return false
			}
		}
		i += len(words)
		return true
	}
	sym := func(v string) bool {
		if i >= len(l.toks) || l.toks[i].Kind != TokenSymbol && l.toks[i].Kind != TokenOperator || l.toks[i].Value != v {
			return false
		}
		i++
		return true
	}
	name, schema := lower, ""
	quoted := l.i > 0 && l.toks[l.i-1].Kind == TokenQuotedIdent
	switch {
	case lower == "pg_catalog":
		if !sym(".") || i >= len(l.toks) {
			return "", "", 0, false
		}
		schema, name = "pg_catalog.", l.toks[i].Value
		if l.toks[i].Kind != TokenQuotedIdent {
			name = strings.ToLower(name)
		}
		i++
	case quoted:
	case lower == "national" && (word("character") || word("char")):
		name = "nchar"
	}
	varying := false
	if schema == "" && !quoted {
		switch name {
		case "char", "character", "nchar":
			if varying = word("varying"); varying {
				name = "varchar"
			}
		case "bit":
			if varying = word("varying"); varying {
				name = "varbit"
			}
		}
	}
	if !typmodLitTypes[name] {
		return "", "", 0, false
	}
	var args []string
	if sym("(") {
		for {
			sign := ""
			if sym("-") {
				sign = "-"
			}
			if i >= len(l.toks) || l.toks[i].Kind != TokenIntLit {
				return "", "", 0, false
			}
			args = append(args, sign+l.toks[i].Value)
			i++
			if sym(")") {
				break
			}
			if !sym(",") {
				return "", "", 0, false
			}
		}
		if schema == "" && !quoted && (name == "time" || name == "timestamp") {
			if word("with", "time", "zone") {
				name += "tz"
			} else {
				word("without", "time", "zone")
			}
		}
	}
	if len(args) == 0 && !varying || i >= len(l.toks) || l.toks[i].Kind != TokenStringLit {
		return "", "", 0, false
	}
	str := l.toks[i]
	l.i = i + 1
	spec = schema + name
	if len(args) > 0 {
		spec += "(" + strings.Join(args, ",") + ")"
	}
	return spec, str.Value, str.Pos, true
}

// peekTypedLitForm matches the typed-literal forms knownTypeNames does not
// cover, starting after the type-name token just consumed (lower is its
// text), and consumes them. spec is the type: "name", "name(a,b)" or
// "schema.name".
func (l *lexerState) peekTypedLitForm(lower string) (spec, val string, pos int, ok bool) {
	i := l.i
	tok := func(k int) (Token, bool) {
		if i+k >= len(l.toks) {
			return Token{}, false
		}
		return l.toks[i+k], true
	}
	isSym := func(t Token, s string) bool { return t.Kind == TokenSymbol && t.Value == s }
	if spec, val, pos, ok = l.peekTypmodLit(lower); ok {
		return spec, val, pos, ok
	}
	// DOUBLE PRECISION 'x'
	if lower == "double" {
		if p, ok1 := tok(0); ok1 && strings.EqualFold(p.Value, "precision") {
			if s, ok2 := tok(1); ok2 && s.Kind == TokenStringLit {
				l.i = i + 2
				return "float8", s.Value, s.Pos, true
			}
		}
		return "", "", 0, false
	}
	// schema.name 'x' — gram.y func_name Sconst with a qualified name. A
	// qualified name directly followed by a string is a typed literal
	// wherever it appears (option names are never qualified), so any schema
	// folds; pg_catalog keeps its known-type list. M0149-0001h1a85.
	if lower != "pg_catalog" {
		dot, ok1 := tok(0)
		name, ok2 := tok(1)
		s, ok3 := tok(2)
		if ok1 && ok2 && ok3 && isSym(dot, ".") && s.Kind == TokenStringLit &&
			(name.Kind == TokenIdent || name.Kind == TokenQuotedIdent) {
			n := name.Value
			if name.Kind != TokenQuotedIdent {
				n = strings.ToLower(n)
			}
			l.i = i + 3
			return lower + "." + n, s.Value, s.Pos, true
		}
	}
	// pg_catalog.name 'x'
	if lower == "pg_catalog" {
		dot, ok1 := tok(0)
		name, ok2 := tok(1)
		s, ok3 := tok(2)
		if ok1 && ok2 && ok3 && isSym(dot, ".") && s.Kind == TokenStringLit &&
			(name.Kind == TokenIdent || name.Kind == TokenKeyword || name.Kind == TokenQuotedIdent) {
			n := name.Value
			if name.Kind != TokenQuotedIdent {
				n = strings.ToLower(n)
			}
			if _, known := knownTypeNames[n]; known || castLitTypes[n] {
				l.i = i + 3
				return "pg_catalog." + n, s.Value, s.Pos, true
			}
		}
		return "", "", 0, false
	}
	// name 'x' for the types knownTypeNames leaves out
	if castLitTypes[lower] {
		if s, ok1 := tok(0); ok1 && s.Kind == TokenStringLit {
			l.i = i + 1
			return lower, s.Value, s.Pos, true
		}
	}
	return "", "", 0, false
}

// peek maps the next raw token WITHOUT consuming it (a pure function of the
// slice — which is why pushback-free lookahead works here).
func (l *lexerState) peek() lexResult { return l.mapToken(l.i) }

// raw consumes and maps the next token.
func (l *lexerState) raw() lexResult {
	r := l.mapToken(l.i)
	l.i++
	return r
}

func (l *lexerState) mapToken(i int) lexResult {
	if i >= len(l.toks) {
		// EOF contract for goyacc's yylex1: return <= 0 and it becomes $end
		// (yyTok1[0]). Returning a positive number here would be misread as
		// an ASCII char code — the original infinite-loop/syntax-error bug.
		return lexResult{term: 0}
	}
	t := l.toks[i]
	switch t.Kind {
	case TokenEOF:
		// The legacy lexer appends an explicit EOF token; same contract.
		return lexResult{term: 0}
	case TokenIdent, TokenKeyword:
		lower := downcaseIdentifier(t.Value)
		if term, ok := keywordTerm[lower]; ok {
			return lexResult{term: term, str: lower, pos: t.Pos, text: t.Value}
		}
		// Unquoted identifiers fold to lowercase upstream (scan.l).
		return lexResult{term: termIDENT, str: lower, pos: t.Pos, text: t.Value}
	case TokenQuotedIdent:
		// Quoted identifiers are never keywords; Value is decoded/unquoted.
		return lexResult{term: termIDENT, str: t.Value, pos: t.Pos, text: t.Value}
	case TokenStringLit:
		return lexResult{term: termSCONST, str: t.Value, pos: t.Pos, text: t.Value}
	case TokenIntLit:
		// scan.l process_integer_literal: a literal that does not FIT is
		// re-delivered as FCONST and kept as text, never truncated. Atoi's
		// error was being dropped, and Atoi SATURATES — so
		// `SELECT 9223372036854775808` silently became MaxInt64 and
		// `99999999999999999999::int8` returned a value instead of raising
		// 22003. Upstream's cutoff is int32 because its Iconst is int32;
		// goopg's IntegerConst is int64, and the legacy lexer draws the line
		// there too, so int64 is the boundary that keeps the two ASTs equal.
		n, err := parseIntLiteral(t.Value)
		if err != nil {
			// intLiteralOverflowText converts 0b/0o/0x-prefixed text to
			// decimal — the FCONST/NumericConst path downstream only
			// understands base 10 (M0097-0003 sibling fix: parseIntLiteral
			// already knew the base, mapToken did not).
			return lexResult{term: termFCONST, str: intLiteralOverflowText(t.Value), pos: t.Pos, text: t.Value}
		}
		return lexResult{term: termICONST, ival: int(n), str: t.Value, pos: t.Pos, text: t.Value}
	case TokenNumericLit:
		return lexResult{term: termFCONST, str: t.Value, pos: t.Pos, text: t.Value}
	case TokenBitStringLit:
		// BCONST vs XCONST split is lossy in the legacy lexer (05-risks #4):
		// both arrive as TokenBitStringLit with a marker byte inside Value.
		// Conformance fixture due at P2; BCONST is the safe default today.
		return lexResult{term: termBCONST, str: t.Value, pos: t.Pos, text: t.Value}
	case TokenParam:
		n, _ := strconv.Atoi(strings.TrimPrefix(t.Value, "$"))
		return lexResult{term: termPARAM, ival: n, str: t.Value, pos: t.Pos, text: t.Value}
	case TokenOperator:
		if name, ok := namedOperator[t.Value]; ok {
			return lexResult{term: resolve(name), str: t.Value, pos: t.Pos, text: t.Value}
		}
		if len(t.Value) == 1 && strings.ContainsRune(scanSelfChars, rune(t.Value[0])) {
			// scan.l's {self} set: single-char operators are char-literal
			// terminals upstream — ASCII code per the yylex1 contract
			// (tables.go). The legacy lexer emits them as TokenOperator.
			//
			// The membership test is load-bearing. Treating EVERY one-character
			// operator as a char terminal made `~`, `&`, `#`, `|`, `@` and `?`
			// unreachable, because the grammar declares only the {self}
			// characters: `a ~ 'x'` was a syntax error while its multi-character
			// siblings `!~` and `~*` parsed fine, since those reach Op.
			return lexResult{term: int(t.Value[0]), str: t.Value, pos: t.Pos, text: t.Value}
		}
		return lexResult{term: resolve("Op"), str: t.Value, pos: t.Pos, text: t.Value}
	case TokenSymbol:
		if len(t.Value) == 1 {
			// goyacc contract: single-char symbols are returned as their
			// ASCII code; yylex1 translates via yyTok1[ascii]. (Sequential
			// yyToknames numbers apply ONLY to named terminals — verified
			// 2026-08-25, see tables.go notes.)
			return lexResult{term: int(t.Value[0]), str: t.Value, pos: t.Pos, text: t.Value}
		}
		// Multi-char symbols shouldn't exist (operators arrive as
		// TokenOperator); fall through to $unk for a clean syntax error.
		return lexResult{term: yyUnkCode, str: t.Value, pos: t.Pos, text: t.Value}
	default:
		return lexResult{term: yyUnkCode, str: t.Value, pos: t.Pos, text: t.Value}
	}
}

// Error implements yyLexer: first error wins; wording follows upstream's
// scanner_yyerror shape ("syntax error at or near "TOKEN""), echoing the
// ORIGINAL source spelling (M0134-0070 fidelity).
func (l *lexerState) Error(msg string) {
	if l.err != nil {
		return
	}
	if msg == memoryExhausted {
		defer func() {
			l.err.Message, l.err.Raw = memoryExhausted+strings.TrimPrefix(l.err.message(), "syntax error"), true
		}()
	}
	if l.lastText == "" {
		end := len(l.src)
		if l.src == "" {
			end = eofPos(l.toks)
		}
		l.err = &SyntaxError{
			Message: "syntax error at end of input",
			Raw:     true,
			Pos:     end,
		}
		return
	}
	// Same STRUCTURED shape as the legacy path (errSyntaxAtCur): Message holds
	// only the offending token's raw source spelling and Error() supplies the
	// "syntax error at or near …" wrapper. Building the whole sentence here
	// with Raw=true produced an identical user-visible string but a different
	// FIELD, which every caller reading err.Message directly could see.
	near := l.lastText
	for _, tk := range l.toks {
		if tk.Pos == l.lastPos {
			near = nearTextOf(l.src, tk)
			break
		}
	}
	l.err = &SyntaxError{Message: near, Pos: l.lastPos}
}

// raise records a SEMANTIC error the grammar detects in an action — a message
// legacy produces after parsing succeeds, not a parse failure. Error() above
// always rewrites its argument into "syntax error at or near X", which is
// exactly wrong for these, so they need their own entry point. raw mirrors
// SyntaxError.Raw: raw errors print their message verbatim, non-raw ones are
// wrapped the way parser.errAtCur's are.
func (l *lexerState) raise(msg string, raw bool, pos int) {
	if l.err != nil {
		return
	}
	l.err = &SyntaxError{Message: msg, Raw: raw, Pos: pos}
}

// directArrayAt reports whether the token at absolute position pos is the
// ARRAY keyword immediately followed by '[' — parseAnyTail's literal test for
// the `ANY (ARRAY[...])` unwrap. Positions come from $<p>N, so a miss means the
// list started with something else (a '(' for instance).
func (l *lexerState) directArrayAt(pos int) bool {
	for i, tk := range l.toks {
		if tk.Pos != pos {
			continue
		}
		if tk.Kind != TokenIdent || !strings.EqualFold(tk.Value, "array") {
			return false
		}
		return i+1 < len(l.toks) && l.toks[i+1].Kind == TokenSymbol && l.toks[i+1].Value == "["
	}
	return false
}
