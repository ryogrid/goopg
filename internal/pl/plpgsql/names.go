package plpgsql

import (
	"fmt"
	"slices"
	"strings"
)

// Outer are the names that a body can use from outside: the function, which is a label too,
// and its parameters and special variables.
type Outer struct {
	Function string
	Vars     []string
	Params   int
	// Refcursors are those of Vars with that type.
	Refcursors []string
}

// labelSep stands between a label and a variable in the name of a target.
const labelSep = "\x01"

// LabeledName is the name of a variable of the block label.
func LabeledName(label, name string) string { return label + labelSep + name }

// CutLabel splits what LabeledName has made; label is empty for another name.
func CutLabel(s string) (label, name string) {
	if label, name, ok := strings.Cut(s, labelSep); ok {
		return label, name
	}
	return "", s
}

// scope is a block or a loop, with its variables.
type scope struct {
	label string
	loop  bool
	vars  []*Declaration
}

func (s *scope) variable(name string) *Declaration {
	for _, d := range s.vars {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// enter opens a scope, until leave is called.
func (p *bodyParser) enter(s scope) (leave func()) {
	p.scopes = append(p.scopes, s)
	return func() { p.scopes = p.scopes[:len(p.scopes)-1] }
}

// variable is plpgsql_ns_lookup: the declaration that the first of the names means, or the
// first two if that is a label, for which used is 2; nil if there is none.
func (p *bodyParser) variable(names []string) (d *Declaration, used int) {
	for _, s := range slices.Backward(p.scopes) {
		if d := s.variable(names[0]); d != nil {
			return aliased(d), 1
		}
		if len(names) > 1 && s.label == names[0] {
			if d := s.variable(names[1]); d != nil {
				return aliased(d), 2
			}
		}
	}
	return nil, 0
}

func aliased(d *Declaration) *Declaration {
	for d.alias != nil {
		d = d.alias
	}
	return d
}

// targetName is the name with which the executor finds the variable that is assigned to:
// one of LabeledName if names has a label. It has the checks of check_assignable and
// word_is_not_variable.
func (p *bodyParser) targetName(pos int, names []string) (string, error) {
	d, used := p.variable(names)
	switch {
	case d == nil && p.outer != nil:
		return "", p.notVariable(pos, names)
	case d != nil && d.Constant:
		return "", &SyntaxError{Pos: pos, Code: "22005", Message: fmt.Sprintf("variable \"%s\" is declared CONSTANT", d.Name)}
	case used == 2:
		names = append([]string{LabeledName(names[0], names[1])}, names[2:]...)
	}
	return strings.Join(names, "."), nil
}

// notVariable is current_token_is_not_variable.
func (p *bodyParser) notVariable(pos int, names []string) error {
	if len(names) == 1 && plUnreservedKeywords[strings.ToLower(names[0])] && p.src[pos] != '"' {
		return &SyntaxError{Pos: pos, Code: "42601", Message: fmt.Sprintf("syntax error at or near \"%s\"", p.src[pos:pos+len(names[0])])}
	}
	names = names[:min(len(names), 3)]
	return &SyntaxError{Pos: pos, Code: "42601", Message: fmt.Sprintf("\"%s\" is not a known variable", strings.Join(names, "."))}
}

// plUnreservedKeywords is pl_unreserved_kwlist.h: words that are no T_WORD unless they name
// a variable.
var plUnreservedKeywords = map[string]bool{
	"absolute": true, "alias": true, "and": true, "array": true, "assert": true, "backward": true,
	"call": true, "chain": true, "close": true, "collate": true, "column": true,
	"column_name": true, "commit": true, "constant": true, "constraint": true,
	"constraint_name": true, "continue": true, "current": true, "cursor": true, "datatype": true,
	"debug": true, "default": true, "detail": true, "diagnostics": true, "do": true, "dump": true,
	"elsif": true, "errcode": true, "error": true, "exception": true, "exit": true, "fetch": true,
	"first": true, "forward": true, "get": true, "hint": true, "import": true, "info": true,
	"insert": true, "is": true, "last": true, "log": true, "merge": true, "message": true,
	"message_text": true, "move": true, "next": true, "no": true, "notice": true, "open": true,
	"option": true, "perform": true, "pg_context": true, "pg_datatype_name": true,
	"pg_exception_context": true, "pg_exception_detail": true, "pg_exception_hint": true,
	"pg_routine_oid": true, "print_strict_params": true, "prior": true, "query": true,
	"raise": true, "relative": true, "return": true, "returned_sqlstate": true, "reverse": true,
	"rollback": true, "row_count": true, "rowtype": true, "schema": true, "schema_name": true,
	"scroll": true, "slice": true, "sqlstate": true, "stacked": true, "table": true,
	"table_name": true, "type": true, "use_column": true, "use_variable": true,
	"variable_conflict": true, "warning": true,
}
