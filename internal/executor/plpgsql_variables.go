package executor

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// plVariable is a parameter or a variable of a PL/pgSQL function. Its slots in the frame
// stay the same for the whole call.
type plVariable struct {
	slot     int
	constant bool
	// fields are those of a composite value.
	fields []catalog.CompositeField
	anonymous bool // fields are those of a ROW constructor that a parameter took
	// cells are the slots with the fields of a row that a query gave, by name; slots are
	// all that were made for them.
	cells map[string]int
	// cursor is set for a bound cursor.
	cursor *plCursor
	slots []int
}

// plScope is the function, a block or a loop, with its variables.
type plScope struct {
	label string
	vars  []shown
}

// shown is a name with its variable and the one that it meant before.
type shown struct {
	name      string
	v, before *plVariable
}

func (f *plpgsqlFrame) newSlot(typ catalog.Type, value Datum) int {
	f.types = append(f.types, normalizeCatalogType(typ))
	f.values = append(f.values, value)
	return len(f.values) - 1
}

// setCall notes the input collation of the call of r, before the parameters are added.
func (f *plpgsqlFrame) setCall(ctx *Context, r *catalog.Routine) {
	if r.InputCollation != "" {
		f.collation, f.cat = r.InputCollation, ctxPlanCatalogBase(ctx)
	}
}

func (f *plpgsqlFrame) setCollation(slot int, name string) {
	if f.collations == nil {
		f.collations = map[int]string{}
	}
	f.collations[slot] = name
}

func (f *plpgsqlFrame) newVariable(typ catalog.Type, value Datum) *plVariable {
	v := &plVariable{slot: f.newSlot(typ, value)}
	if f.collation != "" && optimizer.Collatable(f.cat, f.types[v.slot]) {
		f.setCollation(v.slot, f.collation)
	}
	return v
}

// local is the variable that belongs to key, a declaration or a loop, with a new value.
func (f *plpgsqlFrame) local(key any, typ catalog.Type, value Datum) *plVariable {
	v := f.locals[key]
	if v == nil {
		if f.locals == nil {
			f.locals = map[any]*plVariable{}
		}
		v = f.newVariable(typ, value)
		f.locals[key] = v
		return v
	}
	f.types[v.slot], f.values[v.slot] = normalizeCatalogType(typ), value
	v.fields, v.cells, v.cursor = nil, nil, nil
	return v
}

// openScope begins a block or a loop, until closeScope is called.
func (f *plpgsqlFrame) openScope(label string) { f.scopes = append(f.scopes, plScope{label: label}) }

func (f *plpgsqlFrame) closeScope() {
	s := f.scopes[len(f.scopes)-1]
	for _, n := range slices.Backward(s.vars) {
		if n.before != nil {
			f.names[n.name] = n.before
		} else {
			delete(f.names, n.name)
		}
	}
	f.scopes = f.scopes[:len(f.scopes)-1]
}

// show makes v the variable of a name in the innermost scope.
func (f *plpgsqlFrame) show(name string, v *plVariable) {
	s := &f.scopes[len(f.scopes)-1]
	s.vars = append(s.vars, shown{name, v, f.names[name]})
	f.names[name] = v
}

// scopedVariable is a variable of the innermost scope with the label.
func (f *plpgsqlFrame) scopedVariable(label, name string) *plVariable {
	for i := len(f.scopes) - 1; i >= 0; i-- {
		if f.labelOf(i) == label {
			if v := f.scopes[i].variable(name); v != nil {
				return v
			}
		}
	}
	return nil
}

func (s *plScope) variable(name string) *plVariable {
	for _, n := range s.vars {
		if n.name == name {
			return n.v
		}
	}
	return nil
}

func (f *plpgsqlFrame) labelOf(scope int) string {
	if scope == 0 {
		return f.function
	}
	return f.scopes[scope].label
}

// variable finds a variable by its name or by what plpgsql.LabeledName has made.
func (f *plpgsqlFrame) variable(name string) *plVariable {
	if v := f.names[name]; v != nil {
		return v
	}
	if strings.HasPrefix(name, "$") {
		return f.parameter(name)
	}
	if label, name := plpgsql.CutLabel(name); label != "" {
		return f.scopedVariable(label, name)
	}
	return nil
}

// resolve is plpgsql_ns_lookup for the reference a, a.b or a.b.c: the name for variable, and
// the field if it means one.
func (f *plpgsqlFrame) resolve(a, b, c string) (name, field string, ok bool) {
	if b == "" {
		return a, "", f.names[a] != nil
	}
	if v := f.variable(a); strings.HasPrefix(a, "$") && v != nil && f.isRecord(v) {
		return a, b, c == ""
	}
	for i := len(f.scopes) - 1; i >= 0; i-- {
		s := &f.scopes[i]
		if v := s.variable(a); v != nil && (f.isRecord(v) || f.isTriggerRow(a)) {
			return a, b, c == ""
		}
		if f.labelOf(i) != a {
			continue
		}
		if v := s.variable(b); v != nil && (c == "" || f.isRecord(v) || f.isTriggerRow(b)) {
			if f.names[b] == v {
				return b, c, true
			}
			return plpgsql.LabeledName(a, b), c, true
		}
	}
	return "", "", false
}

func (f *plpgsqlFrame) resolveColumn(x *parser.ColumnRef) (name, field string, ok bool) {
	switch {
	case x.Schema != "":
		return f.resolve(x.Schema, x.Table, x.Column)
	case x.Table != "":
		return f.resolve(x.Table, x.Column, "")
	}
	return f.resolve(x.Column, "", "")
}

// resolveStar is resolve for a.* or a.b.*, which must be a record.
func (f *plpgsqlFrame) resolveStar(x *parser.StarExpr) (name string, ok bool) {
	field := ""
	if x.Schema == "" {
		name, _, ok = f.resolve(x.Table, "", "")
	} else {
		name, field, ok = f.resolve(x.Schema, x.Table, "")
	}
	return name, ok && field == ""
}

// numberParams finds the variables of $1, $2, …, of which some have no name.
func (f *plpgsqlFrame) numberParams(ctx *Context) {
	r, input := f.routine, 0
	if hasResultVar(r) {
		typ := parameterType(r.ReturnType)
		f.resultVar = f.newVariable(typ, NullDatum)
		f.resultVar.fields = fieldsOfType(ctx, typ)
	}
	for i, t := range r.ArgTypes {
		out := i < len(r.ArgModes) && (r.ArgModes[i] == "o" || r.ArgModes[i] == "t")
		at := input
		if r.IsProcedure {
			at = i
		}
		if !out {
			input++
		}
		if i < len(r.ArgNames) && r.ArgNames[i] != "" {
			if v := f.scopes[0].variable(r.ArgNames[i]); v != nil {
				f.params = append(f.params, v)
				continue
			}
		}
		value, typ := NullDatum, parameterType(t)
		if !out && at < len(ctx.Params) {
			value = ctx.Params[at]
			if at < len(f.paramTypes) {
				typ = parameterType(f.paramTypes[at])
			}
		}
		v := f.newVariable(typ, value)
		v.fields = fieldsOfType(ctx, typ)
		f.params = append(f.params, v)
	}
}

// parameter is the variable $n.
func (f *plpgsqlFrame) parameter(name string) *plVariable {
	n, err := strconv.Atoi(strings.TrimPrefix(name, "$"))
	if err != nil {
		return nil
	}
	return f.numbered(n)
}

func (f *plpgsqlFrame) numbered(n int) *plVariable {
	switch {
	case f == nil || n < 0 || n > len(f.params):
		return nil
	case n == 0:
		return f.resultVar
	}
	return f.params[n-1]
}

// aliased is the variable that a declaration with ALIAS FOR names.
func (f *plpgsqlFrame) aliased(names []string) *plVariable {
	if strings.HasPrefix(names[0], "$") {
		return f.parameter(names[0])
	}
	b, c := "", ""
	if len(names) > 1 {
		b = names[1]
	}
	if len(names) > 2 {
		c = names[2]
	}
	if name, _, ok := f.resolve(names[0], b, c); ok {
		return f.variable(name)
	}
	return nil
}

// declare evaluates a declaration and shows its variable.
func (f *plpgsqlFrame) declare(d *plpgsql.Declaration, ctx *Context) error {
	if d.AliasFor != nil {
		v := f.aliased(d.AliasFor)
		if v == nil {
			return &ExecError{Code: "42704", Message: fmt.Sprintf("variable \"%s\" does not exist", strings.Join(d.AliasFor, "."))}
		}
		f.show(d.Name, v)
		return nil
	}
	typ, value, err := f.initialValue(d, ctx)
	if err != nil {
		return err
	}
	var cursor *plCursor
	if d.Cursor != nil {
		cursor = f.declareCursor(d, ctx)
	}
	v := f.local(d, typ, value)
	v.cursor = cursor
	v.constant = d.Constant
	if d.Collate.Name != "" {
		f.setCollation(v.slot, d.Collate.Name)
	}
	if err := f.noteNotNull(d, v.slot); err != nil {
		return err
	}
	v.fields = fieldsOfType(ctx, typ)
	f.show(d.Name, v)
	return nil
}

// fieldsOf are the fields of the composite variable name.
func (f *plpgsqlFrame) fieldsOf(name string) []catalog.CompositeField {
	if v := f.variable(name); v != nil {
		return v.fields
	}
	return nil
}

// cell finds the slot with a field of a record variable or of a trigger's row.
func (f *plpgsqlFrame) cell(name, field string) (int, bool) {
	if v := f.variable(name); v != nil {
		if slot, ok := v.cells[field]; ok {
			return slot, true
		}
	}
	if f.isTriggerRow(name) {
		return f.lookup("_" + name + "_" + field)
	}
	return 0, false
}

func (f *plpgsqlFrame) isTriggerRow(name string) bool {
	return f.trig != nil && (name == "old" || name == "new")
}

// isRecordVar reports whether the named PL/pgSQL variable is a record or
// composite-type variable (as opposed to a plain scalar). Such a variable, when
// bound from a query row, must hold a `(c0,c1,…)` composite value — even for a
// single-column query — so that `var::text` reassembles the composite framing
// the way PostgreSQL's expanded-record representation does. M0118-0008
// (plpgsql-toast assign5/6).
func (f *plpgsqlFrame) isRecordVar(name string) bool {
	v := f.variable(name)
	return v != nil && f.isRecord(v)
}

func (f *plpgsqlFrame) isRecord(v *plVariable) bool {
	return len(v.fields) > 0 || f.types[v.slot].Name == "record" ||
		f.cat != nil && len(catalog.RowTypeColumns(f.cat, f.types[v.slot])) > 0
}

// loopFlow is LOOP_RC_PROCESSING: whether the loop with the label ends after flow, and what
// it then gives to what is around it.
func (f *plpgsqlFrame) loopFlow(label string, flow controlFlow) (leave bool, out controlFlow) {
	if flow != flowExit && flow != flowContinue {
		return flow != flowNone, flow
	}
	if f.exitLabel != "" && f.exitLabel != label {
		return true, flow
	}
	f.exitLabel = ""
	return flow == flowExit, flowNone
}

// bindRecordRowComposite binds a query result row to a record/composite PL/pgSQL
// variable. It (1) sets the cells used for field access (r.a), (2) binds the
// variable itself to a single `(c0,c1,…)` composite Datum, and (3) records its
// field schema, so that `r.field` reads, `r.field := …` field assignment, and
// `r::text` reassembly all observe the row. M0118-0008 (plpgsql-toast assign3/4/5/6).
func bindRecordRowComposite(name string, row Row, schema optimizer.Schema, frame *plpgsqlFrame, ctx *Context) {
	v := frame.variable(name)
	if v == nil {
		return
	}
	if v.cells == nil {
		v.cells = make(map[string]int, len(schema))
	} else {
		clear(v.cells)
	}
	parts := make([]string, len(schema))
	v.fields = make([]catalog.CompositeField, len(schema))
	for i, sc := range schema {
		val := NullDatum
		if i < len(row) {
			val = row[i]
		}
		if !val.IsNull() {
			parts[i] = recordFieldQuote(recordFieldText(ctx, sc.Type, val))
		}
		v.fields[i] = catalog.CompositeField{Name: sc.Name, ColType: fieldTypeText(sc.Type)}
		if frame.isTriggerRow(name) {
			if slot, ok := frame.lookup("_" + name + "_" + sc.Name); ok {
				frame.values[slot] = val
			}
			continue
		}
		if i == len(v.slots) {
			v.slots = append(v.slots, frame.newSlot(sc.Type, val))
		} else {
			frame.values[v.slots[i]], frame.types[v.slots[i]] = val, normalizeCatalogType(sc.Type)
		}
		if _, twice := v.cells[sc.Name]; !twice {
			v.cells[sc.Name] = v.slots[i]
		}
	}
	frame.values[v.slot] = NewStringDatum("(" + strings.Join(parts, ",") + ")")
	if frame.isTriggerRow(name) {
		frame.keepTriggerRow(name)
	}
}
