package parser

import (
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// OperatorName names an operator by its symbol. Schema is empty for one to be
// found along search_path.
type OperatorName struct {
	Schema string
	Name   string
	// Quantifier is "ANY" or "ALL" for `x op ANY (array)`.
	Quantifier string `dump:"omitempty"`
}

// String is the operator as SQL reads it.
func (o *OperatorName) String() string {
	if o.Schema == "" {
		return o.Name
	}
	return "OPERATOR(" + sqlkeywords.QuoteIdentifier(o.Schema) + "." + o.Name + ")"
}

// OperatorSQL renders an operator expression around its rendered arguments, in
// parentheses as ruleutils.c does (get_oper_expr).
func (e *FuncCall) OperatorSQL(args []string) string {
	op := e.Operator.String()
	switch {
	case len(args) == 1:
		return "(" + op + " " + args[0] + ")"
	case e.Operator.Quantifier != "":
		return "(" + args[0] + " " + op + " " + e.Operator.Quantifier + " (" + args[1] + "))"
	}
	return "(" + args[0] + " " + op + " " + args[1] + ")"
}

// NewOperatorCall is an operator expression by name; left is nil for a prefix
// operator.
func NewOperatorCall(pos int, name OperatorName, left, right Expr) *FuncCall {
	args := []Expr{right}
	if left != nil {
		args = []Expr{left, right}
	}
	return &FuncCall{pos: pos, Operator: &name, Args: args}
}

// operatorExpr is an expression with the operator op, schema-qualified or not:
// a BinaryOp or UnaryOp for the operators with an OpCode, else a call that is
// resolved through pg_operator.
func operatorExpr(pos int, op qname, left, right Expr) Expr {
	name := OperatorName{Name: op.parts[len(op.parts)-1]}
	if len(op.parts) > 1 {
		name.Schema = op.parts[0]
	}
	if name.Schema == "" || name.Schema == "pg_catalog" {
		if left != nil {
			if code := ParseBinaryOp(name.Name); code != OpUnknown {
				e := NewBinaryOp(pos, code, left, right)
				e.PgCatalog = name.Schema != ""
				return e
			}
		} else {
			switch name.Name {
			case "-":
				return foldNegate(pos, right)
			case "+":
				return NewUnaryOp(pos, OpUnaryPos, right)
			case "~":
				return NewUnaryOp(pos, OpBitNot, right)
			}
		}
	}
	return NewOperatorCall(pos, name, left, right)
}

// quantifiedOp is `left op ANY|ALL (list)` for the operator spelled op.
func quantifiedOp(l yyLexer, pos int, left Expr, op string, all bool, list []Expr, listPos int) Expr {
	schema, name, qualified := strings.Cut(op, ".")
	if !qualified {
		schema, name = "", op
	}
	if code := ParseBinaryOp(name); code != OpUnknown && (schema == "" || schema == "pg_catalog") {
		var e Expr
		if all {
			e = quantifiedAll(l, pos, left, code, list, listPos)
		} else {
			e = quantifiedAny(l, pos, left, code, nil, list, listPos)
		}
		if in, ok := e.(*InExpr); ok {
			in.PgCatalog = qualified
		}
		return e
	}
	if len(list) != 1 {
		binOp(l, op) // reports the operator
		return nil
	}
	q := "ANY"
	if all {
		q = "ALL"
	}
	return NewOperatorCall(pos, OperatorName{Schema: schema, Name: name, Quantifier: q}, left, list[0])
}

func dottedName(q qname) string { return strings.Join(q.parts, ".") }

// OperatorSpan is an operator in SQL text: a symbol or OPERATOR(schema.symbol).
type OperatorSpan struct {
	Start, End int
	OperatorName
}

// OperatorSpans finds the operators in SQL text.
func OperatorSpans(sql string) ([]OperatorSpan, error) {
	toks, err := Lex(sql)
	if err != nil {
		return nil, err
	}
	var spans []OperatorSpan
	isOp := func(t Token) bool {
		return t.Kind == TokenOperator || t.Kind == TokenSymbol && t.Value == "*"
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if isOp(t) {
			name := t.Value
			if name == "!=" {
				name = "<>"
			}
			spans = append(spans, OperatorSpan{t.Pos, t.Pos + len(t.Value), OperatorName{Name: name}})
			continue
		}
		if t.Kind != TokenIdent && t.Kind != TokenKeyword || !strings.EqualFold(t.Value, "operator") ||
			i+3 >= len(toks) || toks[i+1].Kind != TokenSymbol || toks[i+1].Value != "(" {
			continue
		}
		j, schema := i+2, ""
		if toks[j+1].Kind == TokenSymbol && toks[j+1].Value == "." {
			schema = toks[j].Value
			j += 2
		}
		if j+1 < len(toks) && isOp(toks[j]) && toks[j+1].Value == ")" {
			spans = append(spans, OperatorSpan{t.Pos, toks[j+1].Pos + 1, OperatorName{Schema: schema, Name: toks[j].Value}})
			i = j + 1
		}
	}
	return spans, nil
}
