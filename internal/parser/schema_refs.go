package parser

import (
	"reflect"
	"strings"
	"sync"
)

// SchemaRefs lists the names in stmt that are written with a schema and that
// parse analysis looks up there. The name of an object to be created is not
// one, and neither are column references.
func SchemaRefs(stmt Stmt) []ObjectName {
	refs, _ := SchemaRefsAndLocks(stmt)
	return refs
}

// SchemaRefsAndLocks is SchemaRefs and whether a query in stmt has a FOR UPDATE or a
// similar clause.
func SchemaRefsAndLocks(stmt Stmt) ([]ObjectName, bool) {
	if stmt == nil {
		return nil, false
	}
	c := &schemaRefs{noPos: true}
	c.statement(stmt)
	return c.refs, c.locks
}

// BareNames is the set of the names in stmt that are written without a schema.
func BareNames(stmt Stmt) map[string]bool {
	c := &schemaRefs{bare: map[string]bool{}}
	if stmt != nil {
		c.statement(stmt)
	}
	return c.bare
}

// HasSubquery reports a query that is not the statement itself: a subquery, a
// CTE or the operand of a set operation.
func HasSubquery(stmt Stmt) bool {
	c := &schemaRefs{noPos: true}
	if _, ok := stmt.(*SelectStmt); ok {
		c.queries--
	}
	if stmt != nil {
		c.statement(stmt)
	}
	return c.queries > 0
}

func (c *schemaRefs) statement(stmt Stmt) {
	v := reflect.ValueOf(stmt)
	for v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	if queryTypes[v.Type()] {
		c.noPos = false
	}
	if v.Type() == selectStmtType {
		c.query(v)
	}
	c.fields(v, strings.HasPrefix(v.Type().Name(), "Create"))
}

type schemaRefs struct {
	refs []ObjectName
	bare map[string]bool // nil if not asked for
	// noPos: the names of the current node are looked up without a parse state,
	// so that errors show no position.
	noPos bool
	// queries counts the SelectStmts.
	queries int
	locks   bool // SchemaRefsAndLocks
}

func (c *schemaRefs) query(v reflect.Value) {
	c.queries++
	c.locks = c.locks || v.Field(lockingField).Len() > 0
}

var lockingField = func() int { f, _ := selectStmtType.FieldByName("Locking"); return f.Index[0] }()

var (
	objectNameType = reflect.TypeFor[ObjectName]()
	castExprType   = reflect.TypeFor[CastExpr]()
	funcCallType   = reflect.TypeFor[FuncCall]()
	tableFuncType  = reflect.TypeFor[TableFuncRef]()
	rowsFromType   = reflect.TypeFor[RowsFromEntry]()
	columnRefType  = reflect.TypeFor[ColumnRef]()
	starExprType   = reflect.TypeFor[StarExpr]()
	selectStmtType = reflect.TypeFor[SelectStmt]()
)

func (c *schemaRefs) add(pos int, schema, name string) {
	if schema != "" {
		c.refs = append(c.refs, ObjectName{pos: pos, Schema: schema, Name: name})
	} else if c.bare != nil {
		c.bare[name] = true
	}
}

// ConstantSchemaRefs is SchemaRefs for a string at pos that is read as a value of
// the type typ.
func ConstantSchemaRefs(typ, value string, pos int) []ObjectName {
	c := &schemaRefs{}
	c.constant(ObjectName{Name: typ}, &StringConst{pos: pos, Value: value})
	return c.refs
}

// constant adds the name in a constant of a reg* type.
func (c *schemaRefs) constant(typ ObjectName, e Expr) {
	lit, ok := e.(*StringConst)
	if !ok || typ.Schema != "" && typ.Schema != "pg_catalog" {
		return
	}
	switch typ.Name {
	case "regclass", "regtype", "regproc", "regprocedure", "regoper", "regoperator", "regcollation", "regconfig", "regdictionary":
	default:
		return
	}
	s := strings.TrimSpace(lit.Value)
	parts, part := []string{}, strings.Builder{}
	quoted := false
scan:
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b == '"' && quoted && i+1 < len(s) && s[i+1] == '"':
			part.WriteByte(b)
			i++
		case b == '"':
			quoted = !quoted
		case quoted:
			part.WriteByte(b)
		case b == '.':
			parts = append(parts, strings.TrimSpace(part.String()))
			part.Reset()
		case b == '(' || b == '[':
			break scan
		case 'A' <= b && b <= 'Z':
			part.WriteByte(b + 'a' - 'A')
		default:
			part.WriteByte(b)
		}
	}
	if len(parts) > 0 {
		c.add(lit.pos, parts[len(parts)-1], strings.TrimSpace(part.String()))
	}
}

func (c *schemaRefs) value(v reflect.Value) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			c.value(v.Elem())
		}
	case reflect.Slice, reflect.Array:
		if canHoldName(v.Type().Elem()) {
			for i := range v.Len() {
				c.value(v.Index(i))
			}
		}
	case reflect.Struct:
		switch v.Type() {
		case objectNameType:
			n := v.Interface().(ObjectName)
			if c.noPos {
				n.pos = 0
			}
			c.add(n.pos, n.Schema, n.Name)
			return
		case columnRefType, starExprType:
			return
		}
		switch v.Type() {
		case tableFuncType, rowsFromType: // the schema is in the RangeVar
			c.add(0, "", v.FieldByName("Name").String())
		case castExprType:
			e := v.Interface().(CastExpr)
			c.constant(e.Type, e.Operand)
			c.value(reflect.ValueOf(&e.Operand).Elem())
			c.add(e.typePos, e.Type.Schema, e.Type.Name)
			return
		case funcCallType:
			e := v.Interface().(FuncCall)
			switch e.Name.Name {
			case "nextval", "currval", "setval":
				if len(e.Args) > 0 {
					c.constant(ObjectName{Name: "regclass"}, e.Args[0])
				}
			default:
				if len(e.Args) == 1 {
					c.constant(e.Name, e.Args[0])
				}
			}
			if e.Operator != nil {
				c.add(e.pos, e.Operator.Schema, e.Operator.Name)
			}
		}
		if v.Type() == selectStmtType {
			c.query(v)
		}
		if noPos := c.noPos; queryTypes[v.Type()] {
			c.noPos = false
			defer func() { c.noPos = noPos }()
		}
		c.fields(v, false)
	}
}

var queryTypes = map[reflect.Type]bool{
	reflect.TypeFor[SelectStmt](): true,
	reflect.TypeFor[InsertStmt](): true,
	reflect.TypeFor[UpdateStmt](): true,
	reflect.TypeFor[DeleteStmt](): true,
	reflect.TypeFor[MergeStmt]():  true,
	reflect.TypeFor[FuncCall]():   true,
	reflect.TypeFor[ColumnType](): true,
}

func (c *schemaRefs) fields(v reflect.Value, creates bool) {
	for _, f := range nameFields(v.Type()) {
		if f.schemaOf >= 0 { // written as two fields
			if !creates {
				pos := 0
				if p := v.FieldByName("pos"); p.IsValid() && !c.noPos {
					pos = int(p.Int())
				}
				c.add(pos, v.Field(f.index).String(), v.Field(f.schemaOf).String())
			}
			continue
		}
		if !creates || f.name != "Name" {
			switch noPos := c.noPos; f.name {
			case "LikeTables":
				c.noPos = false
				c.value(v.Field(f.index))
				c.noPos = noPos
			case "ReturnType":
				before := len(c.refs)
				c.value(v.Field(f.index))
				for i := range c.refs[before:] {
					c.refs[before+i].pos = 0
				}
			default:
				c.value(v.Field(f.index))
			}
		}
	}
}

type nameField struct {
	index    int
	name     string
	schemaOf int // for a schema in a string: the field with the name in it, else -1
}

var nameFieldCache sync.Map // reflect.Type -> []nameField

// nameFields are the fields of a node that can hold a name, those of FROM
// first, as a query is analyzed.
func nameFields(t reflect.Type) []nameField {
	if f, ok := nameFieldCache.Load(t); ok {
		return f.([]nameField)
	}
	var from, rest []nameField
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Name == "Schema" && f.Type.Kind() == reflect.String {
			if n, ok := t.FieldByName("Name"); ok && n.Type.Kind() == reflect.String {
				from = append(from, nameField{i, f.Name, n.Index[0]})
			}
			continue
		}
		if !f.IsExported() || !canHoldName(f.Type) || t == funcCallType && f.Name == "Operator" {
			continue
		}
		switch f.Name {
		case "With", "Target", "From", "FromExprs", "Source", "Table", "Base":
			from = append(from, nameField{i, f.Name, -1})
		default:
			rest = append(rest, nameField{i, f.Name, -1})
		}
	}
	out := append(from, rest...)
	nameFieldCache.Store(t, out)
	return out
}

func canHoldName(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Struct:
		return true
	case reflect.Slice, reflect.Array:
		return canHoldName(t.Elem())
	}
	return false
}
