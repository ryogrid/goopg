package parser

import (
	"reflect"
	"strings"
)

// NameRef is a name in SQL text that stands for a relation, a function, a collation or,
// in quotes, a constant of a reg* type.
type NameRef struct {
	Kind         NameRefKind
	Pos          int
	Schema, Name string
	Alias        bool // the relation has one
}

type NameRefKind byte

const (
	RelationRef      NameRefKind = 'r'
	TableFunctionRef NameRefKind = 't' // in FROM
	FunctionRef      NameRefKind = 'f'
	RegclassRef      NameRefKind = 'c' // the text of the constant is in Name
	OperatorRef      NameRefKind = 'o'
	ColumnRelRef     NameRefKind = 'q' // the relation of a column or star, written with a schema
	CollationRef     NameRefKind = 'l'
)

// NameRefs lists the names in a query or an expression that mean an object
// outside of it: not those of its WITH queries.
func NameRefs(node any) []NameRef {
	w := nameRefWalk{seen: map[int]bool{}}
	w.value(reflect.ValueOf(node))
	return w.refs
}

type nameRefWalk struct {
	refs []NameRef
	seen map[int]bool // positions; the tree holds FROM items twice
	with []string // the visible WITH queries
}

func (w *nameRefWalk) add(r NameRef) {
	if !w.seen[r.Pos] {
		w.seen[r.Pos] = true
		w.refs = append(w.refs, r)
	}
}

func (w *nameRefWalk) value(v reflect.Value) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			w.value(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		if canHoldName(v.Type().Elem()) {
			for i := range v.Len() {
				w.value(v.Index(i))
			}
		}
	case reflect.Struct:
		w.node(v)
	}
}

func (w *nameRefWalk) node(v reflect.Value) {
	switch x := v.Interface().(type) {
	case WithClause:
		return // see fields
	case RangeVar:
		switch {
		case x.Subquery != nil:
		case x.TableFunc != nil:
			if x.TableFunc.Name != "" {
				w.add(NameRef{Kind: TableFunctionRef, Pos: x.TableFunc.pos, Schema: x.Schema, Name: x.TableFunc.Name})
			}
		case x.Schema != "" || !w.isWith(x.Name):
			w.add(NameRef{RelationRef, x.pos, x.Schema, x.Name, x.Alias != ""})
		}
	case FuncCall:
		if x.Operator != nil {
			w.add(NameRef{Kind: OperatorRef, Pos: x.pos, Schema: x.Operator.Schema, Name: x.Operator.Name})
		} else if !x.SQLSyntax {
			w.add(NameRef{Kind: FunctionRef, Pos: x.pos, Schema: x.Name.Schema, Name: x.Name.Name})
			switch strings.ToLower(x.Name.Name) {
			case "nextval", "currval", "setval":
				if len(x.Args) > 0 {
					w.regclass(x.Args[0])
				}
			}
		}
	case ColumnRef:
		if x.Schema != "" {
			w.add(NameRef{Kind: ColumnRelRef, Pos: x.pos, Schema: x.Schema, Name: x.Table})
		}
	case StarExpr:
		if x.Schema != "" {
			w.add(NameRef{Kind: ColumnRelRef, Pos: x.pos, Schema: x.Schema, Name: x.Table})
		}
	case CollateExpr:
		w.add(NameRef{Kind: CollationRef, Pos: x.namePos, Schema: x.CollationSchema, Name: x.CollationName})
	case CastExpr:
		if x.Type.Name == "regclass" && (x.Type.Schema == "" || x.Type.Schema == "pg_catalog") {
			w.regclass(x.Operand)
		}
	}
	w.fields(v)
}

func (w *nameRefWalk) regclass(e Expr) {
	if lit, ok := e.(*StringConst); ok {
		w.add(NameRef{Kind: RegclassRef, Pos: lit.pos, Name: lit.Value})
	}
}

// fields visits what is below a node. The queries of its WITH clause come first;
// each sees those before it, and all of them if the clause is RECURSIVE.
func (w *nameRefWalk) fields(v reflect.Value) {
	if f := v.FieldByName("With"); f.IsValid() && f.Type() == reflect.TypeFor[*WithClause]() && !f.IsNil() {
		defer func(n int) { w.with = w.with[:n] }(len(w.with))
		with := f.Interface().(*WithClause)
		if with.Recursive {
			for _, c := range with.CTEs {
				w.with = append(w.with, c.Name)
			}
		}
		for _, c := range with.CTEs {
			w.value(reflect.ValueOf(c.Query))
			w.value(reflect.ValueOf(&c.DMLBody).Elem())
			if !with.Recursive {
				w.with = append(w.with, c.Name)
			}
		}
	}
	for i := range v.NumField() {
		if f := v.Type().Field(i); f.IsExported() && canHoldName(f.Type) {
			w.value(v.Field(i))
		}
	}
}

func (w *nameRefWalk) isWith(name string) bool {
	for _, n := range w.with {
		if n == name {
			return true
		}
	}
	return false
}

// NameSpan is the extent of the name [schema.]name whose first part is at pos,
// or behind ONLY at pos.
func NameSpan(sql string, pos int) (start, end int, ok bool) {
	toks, err := Lex(sql)
	if err != nil {
		return 0, 0, false
	}
	i := 0
	for i < len(toks) && toks[i].Pos < pos {
		i++
	}
	name := func(i int) bool {
		return i < len(toks) && (toks[i].Kind == TokenIdent || toks[i].Kind == TokenQuotedIdent || toks[i].Kind == TokenKeyword)
	}
	if name(i) && toks[i].Kind != TokenQuotedIdent && strings.EqualFold(toks[i].Value, "only") && i+1 < len(toks) {
		if i++; toks[i].Kind == TokenSymbol && toks[i].Value == "(" {
			i++
		}
	}
	if !name(i) {
		return 0, 0, false
	}
	start = toks[i].Pos
	for name(i+2) && toks[i+1].Kind == TokenSymbol && toks[i+1].Value == "." {
		i += 2
	}
	return start, identEnd(sql, toks[i].Pos), true
}

// QualifiedName is a name with a schema in SQL text.
type QualifiedName struct {
	Start, End   int
	Schema, Name string
	Call         bool // a parenthesis follows
	// Alias is what follows as AS alias, which ends at AliasEnd. Columns is the
	// list behind that, which ends at ColumnsEnd.
	Alias      string
	AliasEnd   int
	Columns    []string
	ColumnsEnd int
}

// QualifiedNames lists the pairs name.name in SQL text, which can be columns
// as well.
func QualifiedNames(sql string) []QualifiedName {
	toks, err := Lex(sql)
	if err != nil {
		return nil
	}
	name := func(i int) bool {
		return i < len(toks) && (toks[i].Kind == TokenIdent || toks[i].Kind == TokenQuotedIdent || toks[i].Kind == TokenKeyword)
	}
	symbol := func(i int, s string) bool {
		return i < len(toks) && toks[i].Kind == TokenSymbol && toks[i].Value == s
	}
	var out []QualifiedName
	for i := 0; i+2 < len(toks); i++ {
		if !name(i) || !symbol(i+1, ".") || !name(i+2) || i > 0 && symbol(i-1, ".") {
			continue
		}
		q := QualifiedName{Start: toks[i].Pos, End: identEnd(sql, toks[i+2].Pos), Schema: toks[i].Value, Name: toks[i+2].Value, Call: symbol(i+3, "(")}
		if i+4 < len(toks) && toks[i+3].Kind != TokenQuotedIdent && strings.EqualFold(toks[i+3].Value, "as") && name(i+4) {
			q.Alias, q.AliasEnd = toks[i+4].Value, identEnd(sql, toks[i+4].Pos)
			for j := i + 5; symbol(j, "(") || q.Columns != nil && symbol(j, ","); j += 2 {
				if !name(j + 1) {
					q.Columns = nil
					break
				}
				q.Columns = append(q.Columns, toks[j+1].Value)
				if symbol(j+2, ")") {
					q.ColumnsEnd = toks[j+2].Pos + 1
				}
			}
		}
		out = append(out, q)
	}
	return out
}

// StarEnd is the end of the `*`, t.* or (expression).* that starts at pos, and
// that of the expression in front of `.*`.
func StarEnd(sql string, pos int) (source, end int, ok bool) {
	toks, err := Lex(sql)
	if err != nil {
		return 0, 0, false
	}
	depth, source := 0, pos
	for i, t := range toks {
		if t.Pos < pos || t.Kind != TokenSymbol {
			continue
		}
		switch t.Value {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		case "*":
			if depth == 0 {
				if i > 0 && t.Pos > pos && toks[i-1].Value == "." {
					source = toks[i-1].Pos
				}
				return source, t.Pos + 1, true
			}
		}
	}
	return 0, 0, false
}

func identEnd(sql string, i int) int {
	if len(sql) > i+2 && (sql[i] == 'U' || sql[i] == 'u') && sql[i+1] == '&' && sql[i+2] == '"' {
		i += 2
	}
	if sql[i] != '"' {
		for i < len(sql) && (sql[i] == '_' || sql[i] == '$' || sql[i] >= 0x80 || sql[i] >= '0' && sql[i] <= '9' ||
			sql[i]|0x20 >= 'a' && sql[i]|0x20 <= 'z') {
			i++
		}
		return i
	}
	for i++; i < len(sql); i++ {
		if sql[i] == '"' {
			if i+1 < len(sql) && sql[i+1] == '"' {
				i++
				continue
			}
			return i + 1
		}
	}
	return i
}
