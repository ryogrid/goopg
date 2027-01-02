package executor

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// The text of a stored expression as pg_get_indexdef, pg_get_constraintdef,
// pg_get_expr and the like return it. PostgreSQL stores the analyzed tree with
// its casts; goopg stores SQL. So the expression is analyzed here again, as far
// as its text depends on it, and printed after get_rule_expr (ruleutils.c).

type ruleKind int

const (
	ruleVar ruleKind = iota
	ruleConst
	ruleOp       // OpExpr
	ruleBool     // BoolExpr
	ruleTest     // NullTest, BooleanTest, DistinctExpr
	ruleAny      // ScalarArrayOpExpr
	ruleFunc     // FuncExpr, called by its name
	ruleSyntax   // FuncExpr with SQL syntax
	ruleKeyword  // CoalesceExpr, MinMaxExpr, NullIfExpr, SQLValueFunction
	ruleCastFunc // FuncExpr that is a cast
	ruleRelabel  // RelabelType, CoerceViaIO, ArrayCoerceExpr, CoerceToDomain
	ruleCollate
	ruleCase
	ruleArray
	ruleRow
	ruleSubscript
	ruleField     // FieldSelect
	ruleSublink   // SubLink
	ruleAggregate // Aggref, WindowFunc
	ruleParam     // Param of a SQL function, printed by name (get_parameter)
)

// ruleNode is a node of an analyzed expression.
type ruleNode struct {
	kind   ruleKind
	typ    uint32
	typmod int32
	name   string // variable, function, operator, value of a constant, or keyword
	args   []*ruleNode
	null   bool // a constant
	pos    int  // of a constant in the text
	// implicit is COERCE_IMPLICIT_CAST.
	implicit bool
	names    []string // of the arguments
	variadic bool
	all      bool // ALL instead of ANY
	operand  bool // CASE has an operand, the first of args
	slices   []bool
	syntax   []syntaxPart
	// In the query of a view:
	variable *viewVar // instead of name
	query    *viewQuery
	call     *viewCall
}

// syntaxPart is a text and the argument after it, none if arg is negative.
type syntaxPart struct {
	text    string
	arg     int
	operand bool // in parentheses unless it is simple
}

// exprPrinter prints the expressions of one relation.
type exprPrinter struct {
	ctx   *Context
	funcs *parsefunc.Catalog
	// column returns the type of a column and the name to print.
	column func(*parser.ColumnRef) (typ uint32, typmod int32, name string, ok bool)
	pretty bool // PRETTYFLAG_PAREN
	flat   bool // not PRETTYFLAG_INDENT
	// literal is told the type that a literal gets.
	literal func(pos int, typ uint32, value string)
	// query is the one that the expression is in, and printed what is written now.
	query   *viewQuery
	printed printedQuery

	buf    []byte
	indent int
}

var errNotPrintable = errors.New("not supported")

// tableExprPrinter prints expressions over the columns of tbl. aliases are the
// names under which a trigger or rule knows its row.
func tableExprPrinter(ctx *Context, tbl *catalog.Table, pretty bool, aliases ...string) *exprPrinter {
	return &exprPrinter{ctx: ctx, pretty: pretty,
		column: func(c *parser.ColumnRef) (uint32, int32, string, bool) {
			if len(aliases) > 0 && !slices.Contains(aliases, c.Table) {
				return 0, 0, "", false
			}
			typ, typmod, name, ok := tableColumn(ctx, tbl, c)
			if len(aliases) > 0 {
				name = pgQuoteIdent(c.Table) + "." + name
			}
			return typ, typmod, name, ok
		}}
}

// columnTypeTypmod is atttypid and atttypmod of the column col of tbl.
func columnTypeTypmod(ctx *Context, tbl *catalog.Table, col catalog.Column) (typ uint32, typmod int32) {
	row := buildUserPGAttributeRow(ctx.Catalog, tbl, col)
	at := func(name string) int64 {
		return row[slices.IndexFunc(pgAttributeColumnsPG18(), func(c catalog.Column) bool { return c.Name == name })].Int
	}
	return uint32(at("atttypid")), int32(at("atttypmod"))
}

// tableColumn is the type of a column of tbl.
func tableColumn(ctx *Context, tbl *catalog.Table, c *parser.ColumnRef) (typ uint32, typmod int32, name string, ok bool) {
	if tbl == nil || c.Schema != "" {
		return 0, 0, "", false
	}
	name = pgQuoteIdent(c.Column)
	for _, col := range tbl.Columns {
		if !col.Dropped && col.Name == c.Column {
			typ, typmod = columnTypeTypmod(ctx, tbl, col)
			return typ, typmod, name, true
		}
	}
	if c.Column == "tableoid" {
		return catalog.OIDOID, -1, name, true
	}
	return 0, 0, "", false
}

// print is deparse_expression_pretty. function reports looks_like_function.
func (p *exprPrinter) print(e parser.Expr) (text string, function, ok bool) {
	if p.ctx == nil || e == nil {
		return "", false, false
	}
	n, err := p.analyze(e)
	if err != nil {
		return "", false, false
	}
	p.buf = p.buf[:0]
	p.expr(n, false)
	return string(p.buf), n.kind == ruleFunc || n.kind == ruleSyntax || n.kind == ruleKeyword, true
}

func (p *exprPrinter) analyze(e parser.Expr) (n *ruleNode, err error) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case parsefunc.Unresolved:
			err = errNotPrintable
		default:
			panic(r)
		}
	}()
	if p.funcs == nil {
		p.funcs = parsefunc.NewCatalog(ctxPlanCatalog(p.ctx))
	}
	n, err = p.node(e)
	if err == nil && n.typ == parsefunc.UnknownOID {
		n, err = p.coerce(n, catalog.OIDText, -1, true)
	}
	return n, err
}

func (p *exprPrinter) nodes(list []parser.Expr) (out []*ruleNode, err error) {
	for _, e := range list {
		n, err := p.node(e)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func boolNode(kind ruleKind, name string, args ...*ruleNode) *ruleNode {
	return &ruleNode{kind: kind, typ: catalog.OIDBool, typmod: -1, name: name, args: args}
}

func constNode(typ uint32, value string) *ruleNode {
	return &ruleNode{kind: ruleConst, typ: typ, typmod: -1, name: value}
}

// node is transformExprRecurse.
func (p *exprPrinter) node(e parser.Expr) (*ruleNode, error) {
	if p.query != nil {
		switch x := e.(type) {
		case *parser.ParamRef:
			if n := p.query.paramNode(x.Number - 1); n != nil {
				return n, nil
			}
			return nil, errNotPrintable
		case *parser.ColumnRef:
			return p.query.columnRef(x)
		case *parser.StarExpr: // count(t.*)
			if r := p.query.relation(p.query.space, x.Schema, x.Table); r != nil {
				return p.query.wholeRow(r)
			}
		case *parser.FieldSelect:
			return p.query.field(x)
		case *parser.SubqueryExpr:
			return p.query.sublink("", x.Inner, nil, "", false)
		case *parser.ArraySubqueryExpr:
			return p.query.sublink("ARRAY", x.Inner, nil, "", false)
		case *parser.ExistsExpr:
			n, err := p.query.sublink("EXISTS", x.Subquery, nil, "", false)
			if err == nil && x.Negated {
				n = boolNode(ruleBool, "NOT", n)
			}
			return n, err
		}
	}
	switch x := e.(type) {
	case *parser.ColumnRef:
		if x.Column == "*" {
			return nil, errNotPrintable
		}
		typ, typmod, name, ok := p.column(x)
		if !ok || typ == 0 {
			return nil, errNotPrintable
		}
		return &ruleNode{kind: ruleVar, typ: typ, typmod: typmod, name: name}, nil
	case *parser.IntegerConst:
		if int64(int32(x.Value)) == x.Value {
			return constNode(catalog.OIDInt4, strconv.FormatInt(x.Value, 10)), nil
		}
		return constNode(catalog.OIDInt8, strconv.FormatInt(x.Value, 10)), nil
	case *parser.NumericConst:
		return p.input(x.Value, catalog.OIDNumeric, -1)
	case *parser.StringConst:
		if x.BitString {
			return constNode(catalog.OIDBit, x.Value), nil
		}
		n := constNode(parsefunc.UnknownOID, x.Value)
		n.pos = x.Pos()
		return n, nil
	case *parser.NullConst:
		return &ruleNode{kind: ruleConst, typ: parsefunc.UnknownOID, typmod: -1, null: true}, nil
	case *parser.BooleanConst:
		return constNode(catalog.OIDBool, strconv.FormatBool(x.Value)), nil
	case *parser.TypedStringLit:
		return p.input(x.Value, p.funcs.TypeOID(catalog.Type{Name: x.Type}), -1)
	case *parser.IntervalLit:
		if x.Qualified && x.Typmod != 0 {
			return p.input(x.Value, catalog.OIDInterval, int32(x.Typmod))
		}
		v, err := parser.ParseExpr(catalog.IntervalSQL(x))
		if err != nil {
			return nil, errNotPrintable
		}
		if l, ok := v.(*parser.IntervalLit); ok {
			return p.input(l.Value+" "+l.Unit, catalog.OIDInterval, -1)
		}
		return nil, errNotPrintable
	case *parser.UnaryOp:
		arg, err := p.node(x.Operand)
		if err != nil {
			return nil, err
		}
		if x.Op == parser.OpNot {
			if arg, err = p.coerce(arg, catalog.OIDBool, -1, true); err != nil {
				return nil, err
			}
			return boolNode(ruleBool, "NOT", arg), nil
		}
		if x.Op == parser.OpUnaryNeg && arg.kind == ruleConst && !arg.null && x.Operand != nil {
			switch x.Operand.(type) { // doNegate
			case *parser.IntegerConst, *parser.NumericConst:
				return p.node(negatedLiteral(x.Operand))
			}
		}
		return p.operator(parser.OperatorName{Name: x.Op.String()}, arg)
	case *parser.BinaryOp:
		if x.Op == parser.OpAnd || x.Op == parser.OpOr {
			return p.boolean(x)
		}
		name, ok := parsefunc.BinaryOpNames[x.Op]
		if !ok {
			return nil, errNotPrintable
		}
		left, err := p.node(x.Left)
		if err != nil {
			return nil, err
		}
		pattern, escaped := x.Right.(*parser.LikeEscapePattern)
		right := (*ruleNode)(nil)
		if escaped {
			right, err = p.call(&parser.FuncCall{Name: parser.ObjectName{Name: "like_escape"}, Args: []parser.Expr{pattern.Pattern, pattern.Escape}})
		} else {
			right, err = p.node(x.Right)
		}
		if err != nil {
			return nil, err
		}
		if left.kind == ruleRow || right.kind == ruleRow {
			return nil, errNotPrintable
		}
		return p.operator(parser.OperatorName{Name: name}, left, right)
	case *parser.IsNullExpr:
		arg, err := p.node(x.Operand)
		if err != nil {
			return nil, err
		}
		if arg.typ == parsefunc.UnknownOID {
			if arg, err = p.coerce(arg, catalog.OIDText, -1, true); err != nil {
				return nil, err
			}
		}
		if x.Negated {
			return boolNode(ruleTest, "IS NOT NULL", arg), nil
		}
		return boolNode(ruleTest, "IS NULL", arg), nil
	case *parser.IsBoolExpr:
		arg, err := p.node(x.Operand)
		if err != nil {
			return nil, err
		}
		if arg, err = p.coerce(arg, catalog.OIDBool, -1, true); err != nil {
			return nil, err
		}
		name := "IS "
		if x.Negated {
			name = "IS NOT "
		}
		switch {
		case x.TestTrue:
			name += "TRUE"
		case x.TestFalse:
			name += "FALSE"
		default:
			name += "UNKNOWN"
		}
		return boolNode(ruleTest, name, arg), nil
	case *parser.IsDistinctFromExpr:
		args, err := p.nodes([]parser.Expr{x.Left, x.Right})
		if err != nil {
			return nil, err
		}
		if args[0].null || args[1].null || args[0].kind == ruleRow || args[1].kind == ruleRow {
			return nil, errNotPrintable
		}
		n, err := p.operator(parser.OperatorName{Name: "="}, args...)
		if err != nil {
			return nil, err
		}
		n = boolNode(ruleTest, "IS DISTINCT FROM", n.args...)
		if x.Negated {
			n = boolNode(ruleBool, "NOT", n)
		}
		return n, nil
	case *parser.CollateExpr:
		arg, err := p.node(x.Operand)
		if err != nil {
			return nil, err
		}
		if arg.typ == parsefunc.UnknownOID {
			if arg, err = p.coerce(arg, catalog.OIDText, -1, true); err != nil {
				return nil, err
			}
		}
		parts := strings.Split(x.CollationName, ".")
		for i := range parts {
			parts[i] = pgQuoteIdent(parts[i])
		}
		if x.CollationSchema != "" && x.CollationSchema != "pg_catalog" {
			parts = slices.Insert(parts, 0, pgQuoteIdent(x.CollationSchema))
		}
		return &ruleNode{kind: ruleCollate, typ: arg.typ, typmod: arg.typmod, name: strings.Join(parts, "."), args: []*ruleNode{arg}}, nil
	case *parser.CastExpr:
		return p.cast(x)
	case *parser.InExpr:
		return p.in(x)
	case *parser.CaseExpr:
		return p.caseExpr(x)
	case *parser.ArrayConstructorExpr:
		return p.array(x, 0, -1)
	case *parser.RowExpr:
		args, err := p.nodes(x.Elems)
		if err != nil {
			return nil, err
		}
		return &ruleNode{kind: ruleRow, typ: parsefunc.RecordOID, typmod: -1, args: args}, nil
	case *parser.ArraySubscriptExpr:
		return p.subscript(x)
	case *parser.ExtractExpr:
		arg, err := p.node(x.Source)
		if err != nil {
			return nil, err
		}
		fn, err := p.funcs.ResolveFunction(parsefunc.FuncName{Schema: "pg_catalog", Name: "extract"},
			[]parsefunc.Arg{{Type: parsefunc.UnknownOID, UnknownLiteral: true}, {Type: arg.typ, UnknownLiteral: arg.typ == parsefunc.UnknownOID}})
		if err != nil || fn.ProcInfo == nil {
			return nil, errNotPrintable
		}
		if arg, err = p.coerce(arg, fn.Declared[1], -1, true); err != nil {
			return nil, err
		}
		return &ruleNode{kind: ruleSyntax, typ: fn.Result, typmod: -1, args: []*ruleNode{arg},
			syntax: []syntaxPart{{text: "EXTRACT(" + strings.ToLower(x.Field) + " FROM "}, {text: ")", arg: -1}}}, nil
	case *parser.FuncCall:
		return p.call(x)
	case *parser.GroupingCall:
		args, err := p.nodes(x.Args)
		return &ruleNode{kind: ruleKeyword, typ: catalog.OIDInt4, typmod: -1, name: "GROUPING", args: args}, err
	}
	return nil, errNotPrintable
}

func negatedLiteral(e parser.Expr) parser.Expr {
	switch x := e.(type) {
	case *parser.IntegerConst:
		n := *x
		n.Value = -n.Value
		return &n
	case *parser.NumericConst:
		n := *x
		n.Value = "-" + n.Value
		if v, ok := strings.CutPrefix(n.Value, "--"); ok {
			n.Value = v
		}
		return &n
	}
	return e
}

// boolean makes one list of `a AND b AND c` (makeAndExpr).
func (p *exprPrinter) boolean(x *parser.BinaryOp) (*ruleNode, error) {
	args, err := p.nodes([]parser.Expr{x.Left, x.Right})
	if err != nil {
		return nil, err
	}
	for i := range args {
		if args[i], err = p.coerce(args[i], catalog.OIDBool, -1, true); err != nil {
			return nil, err
		}
	}
	name := x.Op.String()
	left, _ := x.Left.(*parser.BinaryOp)
	if args[0].kind == ruleBool && args[0].name == name && !parser.IsBetween(left) {
		args = append(args[0].args, args[1])
	}
	return boolNode(ruleBool, name, args...), nil
}

// operator is make_op.
func (p *exprPrinter) operator(op parser.OperatorName, args ...*ruleNode) (*ruleNode, error) {
	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = a.typ
	}
	want, ret, err := p.funcs.OperandTypes(op, types)
	if err != nil {
		return nil, err
	}
	n := &ruleNode{kind: ruleOp, typ: ret, typmod: -1, name: op.String()}
	for i, a := range args {
		if a, err = p.coerce(a, want[i], -1, true); err != nil {
			return nil, err
		}
		n.args = append(n.args, a)
	}
	return n, nil
}

// input is the constant that the input function of typ makes of text.
func (p *exprPrinter) input(text string, typ uint32, typmod int32) (*ruleNode, error) {
	if typ == 0 {
		return nil, errNotPrintable
	}
	switch base := p.funcs.GetBaseType(typ); base {
	case catalog.OIDInterval:
		// interval_in alone gets the typmod: it says what '3' means.
		d, err := NullDatum, error(nil)
		if typmod >= 0 {
			d, err = applyIntervalCastTypmod(p.ctx, NewStringDatum(text), int64(typmod), 0)
		} else {
			d, err = evalCast(NewStringDatum(text), "interval", 0, p.ctx)
		}
		if err != nil || d.IsNull() {
			return nil, errNotPrintable
		}
		return &ruleNode{kind: ruleConst, typ: typ, typmod: typmod, name: OutputText(p.ctx, catalog.Type{Name: "interval"}, d)}, nil
	case catalog.OIDText, catalog.OIDVarChar, catalog.OIDBpChar, catalog.OIDName:
		return constNode(typ, text), nil
	default:
		t := p.funcs.Type(base)
		if t == nil {
			return nil, errNotPrintable
		}
		// The value of a name is another one in every session.
		if strings.HasPrefix(t.Name, "reg") || strings.HasPrefix(t.Name, "_reg") {
			return constNode(typ, text), nil
		}
		name := p.funcs.GoopgTypeName(base)
		d, err := evalCast(NewStringDatum(text), name, 0, p.ctx)
		if err != nil || d.IsNull() {
			return nil, errNotPrintable
		}
		out := catalog.Type{Name: strings.TrimSuffix(name, "[]"), IsArray: strings.HasSuffix(name, "[]")}
		if text = OutputText(p.ctx, out, d); base == catalog.OIDBool {
			text = strconv.FormatBool(strings.HasPrefix(text, "t"))
		}
	}
	return constNode(typ, text), nil
}

// coerce is coerce_to_target_type.
func (p *exprPrinter) coerce(n *ruleNode, typ uint32, typmod int32, implicit bool) (*ruleNode, error) {
	if typ == 0 || parsefunc.IsPolymorphic(typ) || typ == parsefunc.AnyOID {
		return n, nil
	}
	from := n
	if n.typ != typ {
		switch base := p.funcs.GetBaseType(typ); {
		case n.typ == parsefunc.UnknownOID && n.kind == ruleConst:
			c := &ruleNode{kind: ruleConst, typ: base, typmod: -1, null: true}
			if !n.null {
				if p.literal != nil {
					p.literal(n.pos, base, n.name)
				}
				var err error
				if c, err = p.input(n.name, base, typmod); err != nil {
					return nil, err
				}
			}
			n = c
			if base != typ {
				n = &ruleNode{kind: ruleRelabel, typ: typ, typmod: -1, args: []*ruleNode{n}, implicit: implicit}
			}
		case typ == parsefunc.RecordOID && p.funcs.Type(p.funcs.GetBaseType(n.typ)).TypType == 'c':
			return n, nil // ISCOMPLEX
		case n.typ == parsefunc.RecordOID && n.kind == ruleRow && base == typ: // coerce_record_to_complex
			cols, ok := compositeCastTarget(p.ctx, p.funcs.GoopgTypeName(typ))
			if !ok || len(cols) != len(n.args) {
				return nil, errNotPrintable
			}
			row := &ruleNode{kind: ruleRow, typ: typ, typmod: -1, implicit: implicit}
			for i, c := range cols {
				t := p.funcs.TypeOID(c.Type)
				a, err := p.coerce(n.args[i], t, p.funcs.ColumnTypmod(t, c.Type.Args), implicit)
				if err != nil {
					return nil, err
				}
				row.args = append(row.args, a)
			}
			return row, nil
		case n.typ == parsefunc.RecordOID || typ == parsefunc.RecordOID:
			return nil, errNotPrintable
		default:
			how := parsefunc.CoerceExplicit
			if implicit {
				how = parsefunc.CoerceImplicit
			}
			path, _ := p.funcs.FindCoercionPathway(typ, n.typ, how)
			if path == parsefunc.PathNone && !p.funcs.IsBinaryCoercible(n.typ, typ) {
				return nil, errNotPrintable
			}
			// A value of a domain is one of its base type.
			if implicit && p.funcs.GetBaseType(n.typ) == typ && n.typ != typ {
				path = parsefunc.PathRelabel
			}
			kind := ruleRelabel
			if path == parsefunc.PathFunc && base == typ {
				kind = ruleCastFunc
			}
			n = &ruleNode{kind: kind, typ: typ, typmod: -1, args: []*ruleNode{n}, implicit: implicit}
		}
	}
	if typmod == n.typmod || typmod < 0 && (implicit || from.typ != typ) {
		return n, nil
	}
	if typmod < 0 { // only to lose the modifier
		if n.kind == ruleConst {
			return &ruleNode{kind: ruleConst, typ: typ, typmod: -1, name: n.name, null: n.null}, nil
		}
		return &ruleNode{kind: ruleRelabel, typ: typ, typmod: -1, args: []*ruleNode{n}}, nil
	}
	// The length is another function around the cast, whose text is one cast.
	if n != from && n.kind != ruleConst {
		n = n.args[0]
	}
	return &ruleNode{kind: ruleCastFunc, typ: typ, typmod: typmod, args: []*ruleNode{n}, implicit: implicit}, nil
}

func (p *exprPrinter) cast(x *parser.CastExpr) (*ruleNode, error) {
	name := x.Type.Name
	if x.Type.Schema != "" {
		name = x.Type.Schema + "." + name
	}
	t := catalog.Type{Name: strings.TrimSuffix(name, "[]"), Args: x.Typmods, IsArray: strings.HasSuffix(name, "[]")}
	typ := p.funcs.TypeOID(t)
	if typ == 0 {
		return nil, errNotPrintable
	}
	typmod := p.funcs.ColumnTypmod(typ, x.Typmods)
	if len(x.Typmods) == 0 && !t.IsArray {
		switch name {
		case "char", "character", "bit": // one character
			if typ == catalog.OIDBpChar || typ == catalog.OIDBit {
				return nil, errNotPrintable
			}
		}
	}
	if a, ok := x.Operand.(*parser.ArrayConstructorExpr); ok && p.funcs.GetElementType(typ) != 0 {
		return p.array(a, typ, typmod)
	}
	arg, err := p.node(x.Operand)
	if err != nil {
		return nil, err
	}
	return p.coerce(arg, typ, typmod, false)
}

// commonType is select_common_type, and coerces args to it.
func (p *exprPrinter) commonType(args []*ruleNode) (uint32, error) {
	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = a.typ
	}
	typ := p.funcs.SelectCommonType(types)
	if typ == 0 {
		return 0, errNotPrintable
	}
	if typ == parsefunc.UnknownOID {
		typ = catalog.OIDText
	}
	for i, a := range args {
		c, err := p.coerce(a, typ, -1, true)
		if err != nil {
			return 0, err
		}
		args[i] = c
	}
	return typ, nil
}

// array is transformArrayExpr; typ is the array type of a cast around it.
func (p *exprPrinter) array(x *parser.ArrayConstructorExpr, typ uint32, typmod int32) (*ruleNode, error) {
	var args []*ruleNode
	nested := false
	for _, e := range x.Elements {
		sub, ok := e.(*parser.ArrayConstructorExpr)
		n, err := (*ruleNode)(nil), error(nil)
		if ok {
			nested = true
			n, err = p.array(sub, typ, typmod)
		} else {
			n, err = p.node(e)
		}
		if err != nil {
			return nil, err
		}
		args = append(args, n)
	}
	err := error(nil)
	if typ != 0 {
		for i := range args {
			if nested {
				if args[i].typ != typ {
					return nil, errNotPrintable
				}
			} else if args[i], err = p.coerce(args[i], p.funcs.GetElementType(typ), typmod, false); err != nil {
				return nil, err
			}
		}
		return &ruleNode{kind: ruleArray, typ: typ, typmod: typmod, args: args}, nil
	}
	if len(args) == 0 {
		return nil, errNotPrintable
	}
	elem, err := p.commonType(args)
	if err != nil {
		return nil, err
	}
	if nested || p.funcs.GetElementType(elem) != 0 && p.funcs.Type(elem).Category == 'A' {
		return &ruleNode{kind: ruleArray, typ: elem, typmod: -1, args: args}, nil
	}
	t := p.funcs.Type(elem)
	if t == nil || t.Array == 0 {
		return nil, errNotPrintable
	}
	return &ruleNode{kind: ruleArray, typ: t.Array, typmod: -1, args: args}, nil
}

// in is transformAExprIn, and transformAExprOpAny for ANY and ALL.
func (p *exprPrinter) in(x *parser.InExpr) (*ruleNode, error) {
	if x.Subquery != nil && p.query != nil {
		op, negated := "=", x.Negated && !x.Quantified
		switch {
		case x.AnyOp != parser.OpUnknown:
			op = parsefunc.BinaryOpNames[x.AnyOp]
		case x.NotEqualAny || x.Negated && x.Quantified:
			op = "<>"
		}
		n, err := p.query.sublink("", x.Subquery, x.Operand, op, x.AllOp || x.Negated && x.Quantified)
		if err == nil && negated {
			n = boolNode(ruleBool, "NOT", n)
		}
		return n, err
	}
	if x.Subquery != nil {
		return nil, errNotPrintable
	}
	args, err := p.nodes(append([]parser.Expr{x.Operand}, x.List...))
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(args, func(a *ruleNode) bool { return a.kind == ruleRow }) {
		return nil, errNotPrintable
	}
	op := "="
	if x.Quantified {
		if x.AnyOp != parser.OpUnknown {
			op = parsefunc.BinaryOpNames[x.AnyOp]
		} else if x.NotEqualAny || x.Negated {
			op = "<>"
		}
		array := args[1]
		if x.SplicedArray {
			if _, err := p.commonType(args[1:]); err != nil {
				return nil, err
			}
			t := p.funcs.Type(args[1].typ)
			if t == nil || t.Array == 0 {
				return nil, errNotPrintable
			}
			array = &ruleNode{kind: ruleArray, typ: t.Array, typmod: -1, args: args[1:]}
		} else if len(args) != 2 {
			return nil, errNotPrintable
		}
		return p.anyOperator(op, args[0], array, x.AllOp || x.Negated)
	}
	if x.AnyOp != parser.OpUnknown || x.NotEqualAny {
		return nil, errNotPrintable
	}
	join := "OR"
	if x.Negated {
		op, join = "<>", "AND"
	}
	var constants, others []*ruleNode
	for _, a := range args[1:] {
		if hasVariable(a) {
			others = append(others, a)
		} else {
			constants = append(constants, a)
		}
	}
	var terms []*ruleNode
	array := uint32(0)
	var all []*ruleNode
	if len(constants) > 1 {
		all = append([]*ruleNode{args[0]}, constants...)
		elem, err := p.commonType(all)
		if err != nil {
			return nil, err
		}
		if t := p.funcs.Type(elem); t != nil {
			array = t.Array
		}
	}
	if array != 0 {
		n, err := p.anyOperator(op, args[0], &ruleNode{kind: ruleArray, typ: array, typmod: -1, args: all[1:]}, x.Negated)
		if err != nil {
			return nil, err
		}
		terms = append(terms, n)
	} else {
		others = args[1:]
	}
	for _, a := range others {
		n, err := p.operator(parser.OperatorName{Name: op}, args[0], a)
		if err != nil {
			return nil, err
		}
		terms = append(terms, n)
	}
	if len(terms) == 1 {
		return terms[0], nil
	}
	return boolNode(ruleBool, join, terms...), nil
}

func hasVariable(n *ruleNode) bool {
	return n.kind == ruleVar || n.kind == ruleSublink || slices.ContainsFunc(n.args, hasVariable)
}

// anyOperator is make_scalar_array_op.
func (p *exprPrinter) anyOperator(op string, left, array *ruleNode, all bool) (*ruleNode, error) {
	elem := uint32(parsefunc.UnknownOID)
	if array.typ != elem {
		elem = p.funcs.GetElementType(p.funcs.GetBaseType(array.typ))
	}
	if elem == 0 {
		return nil, errNotPrintable
	}
	want, _, err := p.funcs.OperandTypes(parser.OperatorName{Name: op}, []uint32{left.typ, elem})
	if err != nil {
		return nil, err
	}
	if left, err = p.coerce(left, want[0], -1, true); err != nil {
		return nil, err
	}
	if want[1] != elem && (elem == parsefunc.UnknownOID || !parsefunc.IsPolymorphic(want[1])) {
		t := p.funcs.Type(want[1])
		if t == nil || t.Array == 0 {
			return nil, errNotPrintable
		}
		if array, err = p.coerce(array, t.Array, -1, true); err != nil {
			return nil, err
		}
	}
	n := boolNode(ruleAny, op, left, array)
	n.all = all
	return n, nil
}

func (p *exprPrinter) caseExpr(x *parser.CaseExpr) (*ruleNode, error) {
	n := &ruleNode{kind: ruleCase, typmod: -1, operand: x.Operand != nil}
	if n.operand {
		arg, err := p.node(x.Operand)
		if err != nil {
			return nil, err
		}
		if arg.typ == parsefunc.UnknownOID {
			if arg, err = p.coerce(arg, catalog.OIDText, -1, true); err != nil {
				return nil, err
			}
		}
		n.args = append(n.args, arg)
	}
	results := []*ruleNode{{kind: ruleConst, typ: parsefunc.UnknownOID, typmod: -1, null: true}}
	if x.Else != nil {
		e, err := p.node(x.Else)
		if err != nil {
			return nil, err
		}
		results[0] = e
	}
	var whens []*ruleNode
	for _, w := range x.Whens {
		when, err := p.node(w.When)
		if err != nil {
			return nil, err
		}
		if n.operand {
			test := *n.args[0]
			cmp, err := p.operator(parser.OperatorName{Name: "="}, &test, when)
			if err != nil {
				return nil, err
			}
			when = cmp.args[1]
		} else if when, err = p.coerce(when, catalog.OIDBool, -1, true); err != nil {
			return nil, err
		}
		then, err := p.node(w.Then)
		if err != nil {
			return nil, err
		}
		whens, results = append(whens, when), append(results, then)
	}
	typ, err := p.commonType(results)
	if err != nil {
		return nil, err
	}
	n.typ = typ
	for i, w := range whens {
		n.args = append(n.args, w, results[i+1])
	}
	n.args = append(n.args, results[0])
	return n, nil
}

func (p *exprPrinter) subscript(x *parser.ArraySubscriptExpr) (*ruleNode, error) {
	n, err := p.node(x.Base)
	if err != nil {
		return nil, err
	}
	elem := p.funcs.GetElementType(n.typ)
	jsonb := p.funcs.GetBaseType(n.typ) == catalog.OIDJsonb
	if jsonb {
		elem = catalog.OIDJsonb
	}
	if n.kind == ruleSubscript && !x.BaseParenthesized {
		elem = n.typ
		if slices.Contains(n.slices, true) || x.IsSlice {
			return nil, errNotPrintable
		}
	} else {
		n = &ruleNode{kind: ruleSubscript, typmod: n.typmod, args: []*ruleNode{n}}
	}
	if elem == 0 || jsonb && x.IsSlice || x.Index == nil || x.IsSlice && x.Upper == nil {
		return nil, errNotPrintable
	}
	bounds := []parser.Expr{x.Index}
	n.typ = elem
	if x.IsSlice {
		bounds, n.typ = append(bounds, x.Upper), n.args[0].typ
	}
	args, err := p.nodes(bounds)
	if err != nil {
		return nil, err
	}
	for i, a := range args {
		to := uint32(catalog.OIDInt4)
		if jsonb {
			name, err := optimizer.JSONBSubscriptType(p.funcs, a.typ)
			if err != nil {
				return nil, err
			}
			to = p.funcs.TypeOID(catalog.Type{Name: name})
		}
		if a, err = p.coerce(a, to, -1, true); err != nil {
			return nil, err
		}
		n.args, n.slices = append(n.args, a), append(n.slices, i > 0)
	}
	return n, nil
}

// call is ParseFuncOrColumn, and the functions with a node of their own.
func (p *exprPrinter) call(x *parser.FuncCall) (*ruleNode, error) {
	if x.Operator != nil {
		args, err := p.nodes(x.Args)
		if err != nil {
			return nil, err
		}
		if x.Operator.Quantifier != "" {
			return nil, errNotPrintable
		}
		return p.operator(*x.Operator, args...)
	}
	if v, ok := x.VariadicArray.(*parser.ArrayConstructorExpr); ok && len(v.Elements) <= len(x.Args) {
		call := *x
		call.Args = append(slices.Clone(x.Args[:len(x.Args)-len(v.Elements)]), v)
		call.Variadic = make([]bool, len(call.Args))
		call.Variadic[len(call.Args)-1] = true
		call.VariadicArray = nil
		x = &call
	}
	if x.Star || x.Distinct || x.Over != nil || x.Filter != nil || len(x.OrderBy) > 0 || len(x.WithinGroup) > 0 || x.VariadicArray != nil {
		if p.query != nil {
			return p.query.call(x)
		}
		return nil, errNotPrintable
	}
	name := x.Name.Name
	if len(x.Args) == 0 && x.Name.Schema == "" && parser.IsNoParenFuncName(name) {
		typ := map[string]uint32{"current_date": catalog.OIDDate, "current_time": catalog.OIDTimeTZ, "current_timestamp": catalog.OIDTimestampTZ,
			"localtime": catalog.OIDTime, "localtimestamp": catalog.OIDTimestamp}[name]
		if typ == 0 {
			typ = catalog.OIDName
		}
		return &ruleNode{kind: ruleKeyword, typ: typ, typmod: -1, name: strings.ToUpper(name)}, nil
	}
	// CURRENT_TIME(p), CURRENT_TIMESTAMP(p), LOCALTIME(p), LOCALTIMESTAMP(p):
	// SVFOP_*_N, printed as the keyword with its precision and typed with it
	// as typmod (get_rule_expr's T_SQLValueFunction). M0150-0050.
	if len(x.Args) == 1 && x.Name.Schema == "" {
		typ := map[string]uint32{"current_time": catalog.OIDTimeTZ, "current_timestamp": catalog.OIDTimestampTZ,
			"localtime": catalog.OIDTime, "localtimestamp": catalog.OIDTimestamp}[name]
		if c, ok := x.Args[0].(*parser.IntegerConst); ok && typ != 0 && c.Value >= 0 {
			prec := min(c.Value, 6) // anytimestamp_typmod_check / anytime_typmod_check clamp to MAX_*_PRECISION
			return &ruleNode{kind: ruleKeyword, typ: typ, typmod: int32(prec), name: fmt.Sprintf("%s(%d)", strings.ToUpper(name), prec)}, nil
		}
	}
	args, err := p.nodes(x.Args)
	if err != nil {
		return nil, err
	}
	if name == parser.JSONIsPredicateFunc && x.SQLSyntax && len(args) == 2 {
		// T_JsonIsPredicate (no pg_proc entry): an unknown operand is text
		// (transformJsonParseArg), the rest prints as written.
		suffix := ""
		if c, ok := x.Args[1].(*parser.StringConst); ok {
			suffix = c.Value
		}
		arg := args[0]
		if arg.typ == parsefunc.UnknownOID {
			if arg, err = p.coerce(arg, catalog.OIDText, -1, true); err != nil {
				return nil, err
			}
		}
		// Printed like a NullTest: parenthesized unless pretty (ruleutils
		// get_rule_expr T_JsonIsPredicate, PRETTY_PAREN).
		return boolNode(ruleTest, "IS JSON"+suffix, arg), nil
	}
	if x.Name.Schema == "" {
		n := &ruleNode{kind: ruleKeyword, typmod: -1, name: strings.ToUpper(name), args: args}
		switch {
		case name == "row": // how the parser gives ROW()
			n.kind, n.typ = ruleRow, parsefunc.RecordOID
			return n, nil
		case len(args) == 0:
		case name == "coalesce", name == "greatest", name == "least":
			n.typ, err = p.commonType(args)
			return n, err
		case name == "nullif" && len(args) == 2:
			op, err := p.operator(parser.OperatorName{Name: "="}, args...)
			if err != nil {
				return nil, err
			}
			n.typ, n.args = args[0].typ, op.args
			if n.typ == parsefunc.UnknownOID {
				n.typ = catalog.OIDText
			}
			return n, nil
		}
	}
	types := make([]parsefunc.Arg, len(args))
	for i, a := range args {
		types[i] = parsefunc.Arg{Type: a.typ, UnknownLiteral: a.typ == parsefunc.UnknownOID && a.kind == ruleConst}
	}
	var names []string
	for i, a := range x.ArgNames {
		if a != "" {
			names = x.ArgNames[i:]
			break
		}
	}
	fn, err := p.funcs.ResolveFunction(parsefunc.FuncName{Schema: x.Name.Schema, Name: x.Name.Name, ArgNames: names, Variadic: x.ExplicitArray()}, types)
	if err != nil {
		return nil, err
	}
	if fn.Coercion != nil {
		return p.coerce(args[0], fn.Coercion.OID, -1, false)
	}
	if fn.Kind != 'f' {
		if p.query != nil {
			return p.query.call(x)
		}
		return nil, errNotPrintable
	}
	actual := make([]uint32, len(fn.Declared))
	for i := range actual {
		if i < len(args) {
			actual[i] = args[i].typ
		} else {
			actual[i] = fn.Declared[i]
		}
	}
	if err := p.funcs.Enforce(fn, actual); err != nil {
		return nil, err
	}
	n := &ruleNode{kind: ruleFunc, typ: fn.Result, typmod: -1, name: catalog.FunctionNameSQL(x.Name), names: x.ArgNames, variadic: x.ExplicitArray()}
	for i, a := range args {
		if a.typ == parsefunc.UnknownOID && parsefunc.IsPolymorphic(fn.Declared[i]) {
			return nil, errNotPrintable
		}
		if a, err = p.coerce(a, fn.Declared[i], -1, true); err != nil {
			return nil, err
		}
		n.args = append(n.args, a)
	}
	if fn.NVArgs > 0 && fn.Declared[len(n.args)-fn.NVArgs] != parsefunc.AnyOID { // the last arguments are elements of an array
		first := len(n.args) - fn.NVArgs
		t := p.funcs.Type(fn.Declared[first])
		if t == nil || t.Array == 0 {
			return nil, errNotPrintable
		}
		array := &ruleNode{kind: ruleArray, typ: t.Array, typmod: -1, args: n.args[first:]}
		n.args, n.variadic = append(slices.Clone(n.args[:first]), array), true
	}
	if x.SQLSyntax {
		if n.syntax = sqlSyntax(name, n.args); n.syntax != nil {
			n.kind = ruleSyntax
		} else {
			n.name = pgQuoteIdent(name)
		}
	}
	return n, nil
}

// sqlSyntax is get_func_sql_syntax.
func sqlSyntax(name string, args []*ruleNode) []syntaxPart {
	list := func(texts ...string) (parts []syntaxPart) {
		for i := range args {
			parts = append(parts, syntaxPart{text: texts[i], arg: i})
		}
		return append(parts, syntaxPart{text: ")", arg: -1})
	}
	// constant is an argument that is a keyword.
	constant := func() string {
		if len(args) == 2 {
			return args[1].name
		}
		return ""
	}
	switch name {
	case "timezone":
		if len(args) == 1 {
			return []syntaxPart{{"(", 0, true}, {" AT LOCAL)", -1, false}}
		}
		return []syntaxPart{{"(", 1, true}, {" AT TIME ZONE ", 0, true}, {")", -1, false}}
	case "overlaps":
		if len(args) == 4 {
			return []syntaxPart{{"((", 0, false}, {", ", 1, false}, {") OVERLAPS (", 2, false}, {", ", 3, false}, {"))", -1, false}}
		}
	case "is_normalized":
		form := constant()
		if form != "" {
			form = " " + form
		}
		return []syntaxPart{{"(", 0, true}, {" IS" + form + " NORMALIZED)", -1, false}}
	case "normalize":
		form := constant()
		if form != "" {
			form = ", " + form
		}
		return []syntaxPart{{"NORMALIZE(", 0, false}, {form + ")", -1, false}}
	case "pg_collation_for":
		return list("COLLATION FOR (")
	case "overlay":
		return list("OVERLAY(", " PLACING ", " FROM ", " FOR ")
	case "position":
		return []syntaxPart{{"POSITION((", 1, false}, {") IN (", 0, false}, {"))", -1, false}}
	case "substring":
		if args[1].typ == catalog.OIDInt4 {
			return list("SUBSTRING(", " FROM ", " FOR ")
		}
		if len(args) == 3 {
			return list("SUBSTRING(", " SIMILAR ", " ESCAPE ")
		}
	case "btrim", "ltrim", "rtrim":
		side := map[string]string{"btrim": "BOTH", "ltrim": "LEADING", "rtrim": "TRAILING"}[name]
		if len(args) == 1 {
			return []syntaxPart{{"TRIM(" + side + " FROM ", 0, false}, {")", -1, false}}
		}
		return []syntaxPart{{"TRIM(" + side + " ", 1, false}, {" FROM ", 0, false}, {")", -1, false}}
	}
	return nil
}

func (p *exprPrinter) add(s string) { p.buf = append(p.buf, s...) }

// keyword is appendContextKeyword.
func (p *exprPrinter) keyword(s string, before, after int) {
	if p.flat {
		if s != "CASE" {
			p.add(" ")
		}
		p.add(s)
		return
	}
	p.contextKeyword(s, before, after, 0)
}

func (p *exprPrinter) list(args []*ruleNode) {
	for i, a := range args {
		if i > 0 {
			p.add(", ")
		}
		p.expr(a, true)
	}
}

// expr is get_rule_expr; implicit shows the implicit casts.
func (p *exprPrinter) expr(n *ruleNode, implicit bool) {
	open, end := "(", ")"
	if p.pretty {
		open, end = "", ""
	}
	switch n.kind {
	case ruleVar:
		p.variable(n, p.printed.prefix, false)
	case ruleParam:
		p.add(n.name)
	case ruleConst:
		p.constant(n, true)
	case ruleOp:
		p.add(open)
		if len(n.args) == 2 {
			p.operand(n.args[0], true, n)
			p.add(" ")
		}
		p.add(n.name + " ")
		p.operand(n.args[len(n.args)-1], true, n)
		p.add(end)
	case ruleBool:
		p.add(open)
		if n.name == "NOT" {
			p.add("NOT ")
		}
		for i, a := range n.args {
			if i > 0 {
				p.add(" " + n.name + " ")
			}
			p.operand(a, false, n)
		}
		p.add(end)
	case ruleTest:
		p.add(open)
		p.operand(n.args[0], !strings.HasSuffix(n.name, "TRUE") && !strings.HasSuffix(n.name, "FALSE") && !strings.HasSuffix(n.name, "UNKNOWN"), n)
		p.add(" " + n.name)
		if len(n.args) == 2 {
			p.add(" ")
			p.operand(n.args[1], true, n)
		}
		p.add(end)
	case ruleAny:
		p.add(open)
		p.operand(n.args[0], true, n)
		if n.all {
			p.add(" " + n.name + " ALL (")
		} else {
			p.add(" " + n.name + " ANY (")
		}
		p.operand(n.args[1], true, n)
		if n.args[1].kind == ruleSublink { // it is no list of values
			p.add("::" + p.typeName(n.args[1].typ, n.args[1].typmod))
		}
		p.add(")" + end)
	case ruleFunc:
		p.add(n.name + "(")
		for i, a := range n.args {
			if i > 0 {
				p.add(", ")
			}
			if n.variadic && i == len(n.args)-1 {
				p.add("VARIADIC ")
			}
			if i < len(n.names) && n.names[i] != "" {
				p.add(pgQuoteIdent(n.names[i]) + " => ")
			}
			p.expr(a, true)
		}
		p.add(")")
	case ruleSyntax:
		for _, part := range n.syntax {
			p.add(part.text)
			switch {
			case part.arg < 0:
			case part.operand:
				p.operand(n.args[part.arg], false, n)
			default:
				p.expr(n.args[part.arg], false)
			}
		}
	case ruleKeyword:
		p.add(n.name)
		if len(n.args) > 0 {
			p.add("(")
			p.list(n.args)
			p.add(")")
		}
	case ruleCastFunc, ruleRelabel:
		arg := n.args[0]
		if n.implicit && !implicit {
			p.operand(arg, false, n)
			return
		}
		// get_coercion_expr
		if arg.kind == ruleConst && arg.typ == n.typ && arg.typmod == -1 && !arg.null {
			p.constant(arg, false)
		} else {
			p.add(open)
			p.operand(arg, false, n)
			p.add(end)
		}
		p.add("::" + p.typeName(n.typ, n.typmod))
	case ruleCollate:
		p.add(open)
		p.operand(n.args[0], implicit, n)
		p.add(" COLLATE " + n.name + end)
	case ruleCase:
		p.keyword("CASE", 0, prettyIndentVar)
		args := n.args
		if n.operand {
			p.add(" ")
			p.expr(args[0], true)
			args = args[1:]
		}
		for ; len(args) > 1; args = args[2:] {
			p.keyword("WHEN ", 0, 0)
			p.expr(args[0], false)
			p.add(" THEN ")
			p.expr(args[1], true)
		}
		p.keyword("ELSE ", 0, 0)
		p.expr(args[0], true)
		p.keyword("END", -prettyIndentVar, 0)
	case ruleArray:
		p.add("ARRAY[")
		p.list(n.args)
		p.add("]")
		if len(n.args) == 0 {
			p.add("::" + p.typeName(n.typ, -1))
		}
	case ruleRow:
		p.add("ROW(")
		for i, a := range n.args {
			if i > 0 {
				p.add(", ")
			}
			p.topExpr(a, true)
		}
		p.add(")")
		if n.typ != parsefunc.RecordOID && !n.implicit {
			p.add("::" + p.typeName(n.typ, -1))
		}
	case ruleSubscript:
		if n.args[0].kind == ruleVar {
			p.expr(n.args[0], implicit)
		} else {
			p.add("(")
			p.expr(n.args[0], implicit)
			p.add(")")
		}
		for i, a := range n.args[1:] {
			if n.slices[i] {
				p.buf[len(p.buf)-1] = ':'
			} else {
				p.add("[")
			}
			p.expr(a, false)
			p.add("]")
		}
	case ruleField:
		arg := n.args[0]
		if paren := arg.kind != ruleSubscript && arg.kind != ruleField; paren {
			p.add("(")
			p.expr(arg, true)
			p.add(")")
		} else {
			p.expr(arg, true)
		}
		p.add("." + pgQuoteIdent(n.name))
	case ruleSublink:
		p.sublink(n)
	case ruleAggregate:
		p.aggregate(n)
	default:
		panic(fmt.Sprintf("kind %d of an expression", n.kind))
	}
}

// operand is get_rule_expr_paren.
func (p *exprPrinter) operand(n *ruleNode, implicit bool, parent *ruleNode) {
	if !p.pretty || simpleRuleNode(n, parent) {
		p.expr(n, implicit)
		return
	}
	p.add("(")
	p.expr(n, implicit)
	p.add(")")
}

// simpleRuleNode is isSimpleNode with PRETTYFLAG_PAREN.
func simpleRuleNode(n, parent *ruleNode) bool {
	switch n.kind {
	case ruleCollate, ruleAny:
		return false
	case ruleRelabel:
		return simpleRuleNode(n.args[0], n)
	case ruleOp, ruleTest, ruleBool, ruleSublink:
	default:
		return true
	}
	if n.kind == ruleOp && parent.kind == ruleOp {
		if len(n.args) != 2 || len(parent.args) != 2 || len(n.name) != 1 || len(parent.name) != 1 {
			return false
		}
		low, high := strings.Contains("+-", n.name), strings.Contains("*/%", n.name)
		lowParent, highParent := strings.Contains("+-", parent.name), strings.Contains("*/%", parent.name)
		return high && lowParent || (low && lowParent || high && highParent) && n == parent.args[0]
	}
	switch parent.kind {
	case ruleBool:
		if n.kind == ruleBool {
			return parent.name != "NOT" && (n.name != "OR" || parent.name == "OR")
		}
		return true
	case ruleFunc, ruleKeyword, ruleSubscript, ruleArray, ruleRow, ruleCase, ruleAggregate:
		return true
	}
	return false
}

// typeName is format_type_with_typemod.
func (p *exprPrinter) typeName(typ uint32, typmod int32) string {
	if elem := p.funcs.GetElementType(typ); typmod < 0 && (typ == catalog.OIDBpChar || typ == catalog.OIDBit || elem == catalog.OIDBpChar || elem == catalog.OIDBit) {
		return p.funcs.FormatType(typ, -1) // "character" would mean one character
	}
	return formatTypeWithTypmod(p.ctx, typ, int64(typmod))
}

// constant is get_const_expr.
func (p *exprPrinter) constant(n *ruleNode, label bool) {
	if n.null {
		p.add("NULL")
		if label {
			p.add("::" + p.typeName(n.typ, -1))
		}
		return
	}
	switch {
	case n.typ == catalog.OIDInt4 && n.name[0] != '-', n.typ == catalog.OIDBool,
		n.typ == catalog.OIDNumeric && n.name[0] >= '0' && n.name[0] <= '9' && strings.ContainsAny(n.name, "eE."):
		p.add(n.name)
		return
	}
	p.add(quoteLiteral(n.name))
	if label && n.typ != parsefunc.UnknownOID {
		p.add("::" + p.typeName(n.typ, n.typmod))
	}
}

// printSQL prints an expression that is stored as SQL.
func (p *exprPrinter) printSQL(sql string) (text string, function, ok bool) {
	e, err := parser.ParseExpr(sql)
	if err != nil {
		return "", false, false
	}
	return p.print(e)
}

// printList prints expressions with commas between them, as indexprs has them.
func (p *exprPrinter) printList(sql string) (string, bool) {
	e, err := parser.ParseExpr("ARRAY[" + sql + "]")
	list, ok := e.(*parser.ArrayConstructorExpr)
	if err != nil || !ok || p.ctx == nil {
		return "", false
	}
	p.buf = p.buf[:0]
	for i, x := range list.Elements {
		n, err := p.analyze(x)
		if err != nil {
			return "", false
		}
		if i > 0 {
			p.add(", ")
		}
		p.expr(n, false)
	}
	return string(p.buf), len(list.Elements) > 0
}

// indexExprText is the text of key column i, an expression, or "".
func indexExprText(ctx *Context, idx *catalog.Index, i int, pretty bool) string {
	if i >= len(idx.Columns) || idx.Columns[i] != "" || idx.Table == nil {
		return ""
	}
	p := tableExprPrinter(ctx, idx.Table, pretty)
	text, function, ok := "", false, false
	if i < len(idx.ColExprs) && idx.ColExprs[i] != nil {
		text, function, ok = p.print(*idx.ColExprs[i])
	} else if i < len(idx.ColExprStrings) {
		text, function, ok = p.printSQL(idx.ColExprStrings[i])
	}
	if ok && !function {
		text = "(" + text + ")"
	}
	return text
}

// predicateText is the text of a condition over the columns of tbl, or sql if
// it cannot be printed.
func predicateText(ctx *Context, tbl *catalog.Table, sql string, pretty bool) string {
	if sql == "" || tbl == nil {
		return sql
	}
	if text, _, ok := tableExprPrinter(ctx, tbl, pretty).printSQL(sql); ok {
		return text
	}
	return sql
}

// buildIndexDefString is pg_get_indexdef_worker for all columns.
func buildIndexDefString(ctx *Context, idx *catalog.Index, pretty bool) string {
	if idx.Table == nil {
		return catalog.BuildIndexDef(idx)
	}
	texts := &catalog.IndexTexts{Keys: make([]string, len(idx.Columns)), Predicate: predicateText(ctx, idx.Table, idx.PredicateString, pretty)}
	schema := idx.Schema
	if schema == "" {
		schema = "public"
	}
	if isOwnTempSchema(ctx, idx.Schema) {
		schema = "pg_temp" // get_namespace_name_or_temp
	}
	texts.Relation = qualifiedText(schema, idx.Table.Name)
	if im := catalog.BaseInMemory(ctx.Catalog); pretty && im != nil {
		texts.Relation = displayRelation(ctx, im, idx.Table)
	}
	for i := range idx.Columns {
		texts.Keys[i] = indexExprText(ctx, idx, i, pretty)
	}
	return catalog.IndexDef(idx, texts)
}

// indexColumnText is pg_get_indexdef_worker for one column, counted from 1.
func indexColumnText(ctx *Context, idx *catalog.Index, column int, pretty bool) string {
	if column > 0 {
		if text := indexExprText(ctx, idx, column-1, pretty); text != "" {
			return text
		}
	}
	text := catalog.BuildIndexDefColumn(idx, column)
	if pretty {
		text = prettyIndexColumn(text)
	}
	return text
}

// checkText is the definition of a CHECK constraint without its attributes.
func checkText(ctx *Context, tbl *catalog.Table, sql string, pretty bool) string {
	if text, _, ok := tableExprPrinter(ctx, tbl, pretty).printSQL(sql); ok {
		return "CHECK (" + text + ")"
	}
	return renderCheckPredicate(sql, pretty)
}

// domainCheckText is checkText for a constraint of a domain over base.
func domainCheckText(ctx *Context, base catalog.Type, sql string, pretty bool) string {
	p := tableExprPrinter(ctx, nil, pretty)
	p.column = func(c *parser.ColumnRef) (uint32, int32, string, bool) {
		if c.Table != "" || c.Column != "value" {
			return 0, 0, "", false
		}
		typ := p.funcs.TypeOID(base)
		return typ, p.funcs.ColumnTypmod(typ, base.Args), "VALUE", true
	}
	if text, _, ok := p.printSQL(sql); ok {
		return "CHECK (" + text + ")"
	}
	if strings.HasPrefix(sql, "VALUE = ANY") {
		return "CHECK ((" + sql + "))"
	}
	return renderDomainCheckPredicate(sql, pretty)
}

// statisticsTexts replaces the expressions of a statistics object by the texts
// that pg_get_statisticsobj_worker prints.
func statisticsTexts(ctx *Context, obj *catalog.StatisticsObject, tbl *catalog.Table) *catalog.StatisticsObject {
	if len(obj.Exprs) == 0 || tbl == nil {
		return obj
	}
	shown := *obj
	shown.Exprs = slices.Clone(obj.Exprs)
	for i, sql := range shown.Exprs {
		p := tableExprPrinter(ctx, tbl, true)
		p.flat = true
		if text, function, ok := p.printSQL(sql); ok {
			if !function {
				text = "(" + text + ")"
			}
			shown.Exprs[i] = text
		}
	}
	return &shown
}
