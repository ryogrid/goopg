package catalog

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
)

// Expressions of the catalogs are stored as text where goopg cannot write a node
// tree, and parsed again at start. FormatExprForAttrdef and the executor's
// defaultExprToSQL share what is here.

// plainName reports whether s stands for itself without quotes, keyword or not.
func plainName(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c == '_' || i > 0 && (c >= '0' && c <= '9' || c == '$')) {
			return false
		}
	}
	return s != ""
}

// FunctionNameSQL is the name of a called function. COALESCE and the like are
// calls here too and must keep their keyword, so a keyword gets quotes only
// after a schema.
func FunctionNameSQL(n parser.ObjectName) string {
	switch {
	case n.Schema != "" && n.Schema != "pg_catalog":
		return sqlkeywords.QuoteIdentifier(n.Schema) + "." + sqlkeywords.QuoteIdentifier(n.Name)
	case n.Schema != "":
		return n.Schema + "." + n.Name
	case !plainName(n.Name):
		return sqlkeywords.QuoteIdentifier(n.Name)
	}
	return n.Name
}

// QualifiedNameSQL is schema.name, each quoted where it has to be.
func QualifiedNameSQL(schema, name string) string {
	return sqlkeywords.QuoteIdentifier(schema) + "." + sqlkeywords.QuoteIdentifier(name)
}

// StringSQL is a string or bit string literal.
func StringSQL(v *parser.StringConst) string {
	s := "'" + strings.ReplaceAll(v.Value, "'", "''") + "'"
	if v.BitString {
		return "B" + s
	}
	return s
}

// CallSQL is a function call with its arguments, already text.
func CallSQL(v *parser.FuncCall, args []string) string {
	if v.SQLSyntax {
		if s := syntaxCallSQL(v, args); s != "" {
			return s
		}
	}
	if v.Name.Schema == "" && strings.EqualFold(v.Name.Name, "row") {
		return rowSQL(v.Args, args)
	}
	return FunctionNameSQL(v.Name) + "(" + parser.ArgListSQL(args, v.ArgNames, v.ExplicitArray()) + ")"
}

// rowSQL is a RowExpr: an untyped string in it is text.
func rowSQL(elems []parser.Expr, args []string) string {
	for i, e := range elems {
		if _, ok := e.(*parser.StringConst); ok {
			args[i] += "::text"
		}
	}
	return "ROW(" + strings.Join(args, ", ") + ")"
}

// syntaxCallSQL is a call that was written with special syntax, which pg_get_expr
// shows again.
func syntaxCallSQL(v *parser.FuncCall, args []string) string {
	n := len(args)
	with := func(words ...string) string { // the words before the arguments
		if n > len(words) {
			return ""
		}
		var b strings.Builder
		for i, a := range args {
			b.WriteString(words[i] + a)
		}
		return b.String() + ")"
	}
	form := "" // of a normalization, a keyword
	if n == 2 {
		if c, ok := v.Args[1].(*parser.StringConst); ok {
			form = c.Value
		}
	}
	switch name := strings.ToLower(v.Name.Name); {
	case name == "timezone" && n == 1:
		return "(" + args[0] + " AT LOCAL)"
	case name == "timezone" && n == 2:
		return "(" + args[1] + " AT TIME ZONE " + args[0] + ")"
	case name == "is_normalized" && n == 1:
		return "(" + args[0] + " IS NORMALIZED)"
	case name == "is_normalized" && form != "":
		return "(" + args[0] + " IS " + form + " NORMALIZED)"
	case name == "normalize" && n == 1:
		return "NORMALIZE(" + args[0] + ")"
	case name == "normalize" && form != "":
		return "NORMALIZE(" + args[0] + ", " + form + ")"
	case name == "pg_collation_for" && n == 1:
		return "COLLATION FOR (" + args[0] + ")"
	case name == "overlay" && n >= 3:
		return with("OVERLAY(", " PLACING ", " FROM ", " FOR ")
	case name == "position" && n == 2:
		return "POSITION((" + args[1] + ") IN (" + args[0] + "))"
	case name == "substring" && n >= 2:
		return with("SUBSTRING(", " FROM ", " FOR ")
	case n == 1 || n == 2:
		side := map[string]string{"btrim": "BOTH", "ltrim": "LEADING", "rtrim": "TRAILING"}[name]
		if side == "" {
			return ""
		}
		if n == 2 {
			side += " " + args[1]
		}
		return "TRIM(" + side + " FROM " + args[0] + ")"
	}
	return ""
}

// CastSQL is operand::type for the operand's text.
func CastSQL(v *parser.CastExpr, operand string) string {
	switch v.Operand.(type) {
	case *parser.IsNullExpr, *parser.IsBoolExpr, *parser.IsDistinctFromExpr, *parser.UnaryOp, *parser.IntervalLit, *parser.TypedStringLit:
		if !strings.HasPrefix(operand, "(") && !strings.HasPrefix(operand, "'") {
			operand = "(" + operand + ")"
		}
	}
	name, dims, _ := strings.Cut(v.Type.Name, "[")
	if dims != "" {
		dims = "[" + dims
	}
	schema := v.Type.Schema
	if i := strings.LastIndexByte(name, '.'); i > 0 && schema == "" && sqlkeywords.IsBuiltinTypeName(name[i+1:]) {
		schema, name = name[:i], name[i+1:] // see sqlkeywords.QualifyTypeName
	}
	// Names with a space are the types of the grammar (double precision).
	if schema != "" || !plainName(strings.ReplaceAll(name, " ", "_")) {
		name = sqlkeywords.QuoteIdentifier(name)
	}
	if len(v.Typmods) > 0 {
		mods := make([]string, len(v.Typmods))
		for i, m := range v.Typmods {
			mods[i] = fmt.Sprint(m)
		}
		// timestamp(3) with time zone
		first, rest, more := strings.Cut(name, " with")
		name = first + "(" + strings.Join(mods, ",") + ")"
		if more {
			name += " with" + rest
		}
	}
	if schema != "" {
		name = sqlkeywords.QuoteIdentifier(schema) + "." + name
	}
	return operand + "::" + name + dims
}

// IntervalSQL is an INTERVAL literal. The unit after the string cuts the value
// off at that unit, so a value from inside the string stays there.
func IntervalSQL(v *parser.IntervalLit) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	if v.PreComputed {
		var parts []string
		add := func(n int64, unit string) {
			if n != 0 {
				parts = append(parts, fmt.Sprintf("%d %s", n, unit))
			}
		}
		add(int64(v.PreMonths), "month")
		add(int64(v.PreDays), "day")
		add(v.PreMicros, "microsecond")
		if len(parts) == 0 {
			parts = []string{"0 second"}
		}
		return "INTERVAL " + quote(strings.Join(parts, " "))
	}
	if !v.Qualified && strings.Trim(v.Value, "+-0123456789") != "" {
		return "INTERVAL " + quote(v.Value+" "+v.Unit)
	}
	if v.Typmod != 0 {
		if fields := datetime.IntervalTypmodSQL(v.Typmod); fields[0] != '(' {
			return "INTERVAL " + quote(v.Value) + fields
		} else {
			return "INTERVAL" + fields + " " + quote(v.Value)
		}
	}
	s := "INTERVAL " + quote(v.Value) + " " + v.Unit
	if v.HasPrec {
		s += fmt.Sprintf("(%d)", v.Prec)
	}
	return s
}

// OperatorExprSQL is left op right with the parentheses of pg_get_expr. The
// pattern of LIKE has its ESCAPE.
func OperatorExprSQL(v *parser.BinaryOp, sql func(parser.Expr) string) string {
	right := ""
	if p, ok := v.Right.(*parser.LikeEscapePattern); ok {
		right = sql(p.Pattern) + " ESCAPE " + sql(p.Escape)
	} else {
		right = sql(v.Right)
	}
	return "(" + sql(v.Left) + " " + v.Op.String() + " " + right + ")"
}

// OtherExprSQL covers the expressions that the two functions do not have
// themselves; false, if it does not know e either.
func OtherExprSQL(e parser.Expr, sql func(parser.Expr) string) (string, bool) {
	list := func(l []parser.Expr) string {
		items := make([]string, len(l))
		for i, x := range l {
			items[i] = sql(x)
		}
		return strings.Join(items, ", ")
	}
	switch v := e.(type) {
	case *parser.UnaryOp:
		return "(" + v.Op.String() + " " + sql(v.Operand) + ")", true
	case *parser.ExtractExpr:
		return "EXTRACT(" + sqlkeywords.QuoteIdentifier(v.Field) + " FROM " + sql(v.Source) + ")", true
	case *parser.SimilarToPattern:
		s := "(" + sql(v.Left)
		if v.Negate {
			s += " NOT"
		}
		s += " SIMILAR TO " + sql(v.Pattern)
		if v.Escape != nil {
			s += " ESCAPE " + sql(v.Escape)
		}
		return s + ")", true
	case *parser.FieldSelect:
		return "(" + sql(v.Arg) + ")." + sqlkeywords.QuoteIdentifier(v.Field), true
	case *parser.ArraySubscriptExpr:
		base := sql(v.Base)
		switch v.Base.(type) {
		case *parser.ColumnRef:
		case *parser.ArraySubscriptExpr:
			if v.BaseParenthesized {
				base = "(" + base + ")"
			}
		default:
			base = "(" + base + ")"
		}
		if !v.IsSlice {
			return base + "[" + sql(v.Index) + "]", true
		}
		return base + "[" + sql(v.Index) + ":" + sql(v.Upper) + "]", true
	case *parser.InExpr:
		if v.Subquery != nil {
			return "", false
		}
		if !v.Quantified && v.AnyOp == parser.OpUnknown && !v.NotEqualAny {
			op := " IN ("
			if v.Negated {
				op = " NOT IN ("
			}
			return "(" + sql(v.Operand) + op + list(v.List) + "))", true
		}
		op, all := v.AnyOp.String(), v.AllOp
		switch {
		case v.AnyOp != parser.OpUnknown:
		case v.NotEqualAny:
			op = "<>"
		case v.Negated:
			op, all = "<>", true
		default:
			op = "="
		}
		array := list(v.List)
		if v.SplicedArray || len(v.List) != 1 {
			array = "ARRAY[" + array + "]"
		}
		if all {
			return "(" + sql(v.Operand) + " " + op + " ALL (" + array + "))", true
		}
		return "(" + sql(v.Operand) + " " + op + " ANY (" + array + "))", true
	}
	return "", false
}

// unreadableDefault is the name of the call that stands for a default the server
// could not read at start. No statement can give this name.
const unreadableDefault = "\x00unreadable default"

// UnreadableDefault keeps the text of such a default. Using it is an error; a NULL
// in its place would be wrong data.
func UnreadableDefault(relation, column, text string) parser.Expr {
	return &parser.FuncCall{Name: parser.ObjectName{Name: unreadableDefault},
		Args: []parser.Expr{&parser.StringConst{Value: text}, &parser.StringConst{Value: relation}, &parser.StringConst{Value: column}}}
}

// UnreadableDefaultOf returns what UnreadableDefault was given.
func UnreadableDefaultOf(e parser.Expr) (relation, column, text string, ok bool) {
	c, isCall := e.(*parser.FuncCall)
	if !isCall || c.Name.Name != unreadableDefault || len(c.Args) != 3 {
		return "", "", "", false
	}
	s := func(i int) string { return c.Args[i].(*parser.StringConst).Value }
	return s(1), s(2), s(0), true
}
