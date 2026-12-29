package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// setVariable stores v in the variable name, which has the slot idx.
func (frame *plpgsqlFrame) setVariable(ctx *Context, idx int, name string, v Datum) error {
	if frame.isTriggerField(name) {
		if strings.HasPrefix(name, "_new_") {
			frame.trig.changed = true
		}
		// The slot of the field has the type below the domain.
		for i, c := range frame.trig.Cols {
			if c.Name == name[len("_new_"):] {
				if err := frame.trig.checkDomain(ctx, i, v); err != nil {
					return err
				}
			}
		}
	}
	if err := frame.checkNotNull(idx, v); err != nil {
		return err
	}
	frame.values[idx] = v
	if v.IsNull() && frame.isTriggerRow(name) {
		frame.forgetTriggerRow(name)
	}
	frame.syncTriggerRow(ctx, name)
	return nil
}

// keepTriggerRow puts the fields of OLD or NEW, which was assigned as a whole, into the row.
func (f *plpgsqlFrame) keepTriggerRow(name string) {
	old := f.trig.NewRow
	if name == "old" {
		old = f.trig.OldRow
	}
	row := make(Row, max(len(old), len(f.trig.Cols)))
	copy(row, old)
	for i, c := range f.trig.Cols {
		if idx, ok := f.lookup("_" + name + "_" + c.Name); ok {
			row[i] = f.values[idx]
		}
	}
	if name == "old" {
		f.trig.OldRow = row
	} else {
		f.trig.NewRow, f.trig.changed = row, true
	}
}

// forgetTriggerRow makes OLD or NEW a row that there is none of, as `new := NULL` does.
func (f *plpgsqlFrame) forgetTriggerRow(name string) {
	if name == "old" {
		f.trig.OldRow = nil
	} else {
		f.trig.NewRow, f.trig.changed = nil, true
	}
	for _, c := range f.trig.Cols {
		if idx, ok := f.lookup("_" + name + "_" + c.Name); ok {
			f.values[idx] = NullDatum
		}
	}
}

// syncTriggerRow puts the value of the variable name, if it is a field of OLD or NEW,
// into the row, for the statements that read it whole. A row that the event does not
// have is one from then on. The caller's row stays as it is: RETURNING and later
// triggers read it.
func (f *plpgsqlFrame) syncTriggerRow(ctx *Context, name string) {
	if !f.isTriggerField(name) {
		return
	}
	row, prefix := &f.trig.OldRow, "_old_"
	if strings.HasPrefix(name, "_new_") {
		row, prefix = &f.trig.NewRow, "_new_"
	}
	if *row = slices.Clone(*row); *row == nil {
		*row = make(Row, len(f.trig.Cols))
		for i := range *row {
			(*row)[i] = NullDatum
		}
	}
	for i, c := range f.trig.Cols {
		if idx, ok := f.lookup(name); ok && c.Name == name[len(prefix):] && i < len(*row) {
			(*row)[i] = f.values[idx]
		}
	}
	if whole, ok := f.lookup(prefix[1:4]); ok {
		f.values[whole] = NewStringDatum(rowToCompositeText(ctx, f.trig.Cols, *row))
	}
}

// fieldOf finds a field of the composite variable name: the slot of the variable, the
// number of the field and its type.
func (f *plpgsqlFrame) fieldOf(ctx *Context, name, field string, pos int) (idx, i int, typ catalog.Type, err error) {
	idx, ok := f.lookup(name)
	if !ok {
		return 0, 0, typ, &ExecError{Code: "42601", Pos: pos, Message: fmt.Sprintf("\"%s.%s\" is not a known variable", name, field)}
	}
	fields := f.fieldsOf(name)
	i = slices.IndexFunc(fields, func(c catalog.CompositeField) bool { return c.Name == field })
	if i < 0 {
		return 0, 0, typ, f.noField(name, field)
	}
	return idx, i, declaredFieldType(ctx, fields[i]), nil
}

// setRecordFields sets the fields of the variable name, if it is a record, to those of its
// new value, which e gave.
func (f *plpgsqlFrame) setRecordFields(ctx *Context, idx int, name string, e parser.Expr) error {
	if !f.isRecordVar(name) || f.types[idx].IsArray {
		return nil
	}
	var cols []catalog.Column
	if f.types[idx].Name == "record" {
		cols = f.recordTypes(ctx, e) // before the fields of the old value go, as e may name the variable
	} else {
		for _, c := range fieldsOfType(ctx, f.types[idx]) {
			cols = append(cols, catalog.Column{Name: c.Name, Type: declaredFieldType(ctx, c)})
		}
	}
	v := f.values[idx]
	if v.IsNull() || cols == nil {
		of := f.variable(name)
		of.fields, of.cells = fieldsOfType(ctx, f.types[idx]), nil
		return nil
	}
	vals, nulls, err := recordFields(v.StringValue(), len(cols))
	if err != nil {
		return err
	}
	row, schema := make(Row, len(cols)), make(optimizer.Schema, len(cols))
	for i, c := range cols {
		row[i], schema[i] = NullDatum, optimizer.SchemaColumn{Name: c.Name, Type: c.Type}
		if !nulls[i] {
			if row[i], err = typedFieldInput(ctx, c.Type, vals[i], 0); err != nil {
				return err
			}
		}
	}
	bindRecordRowComposite(name, row, schema, f, ctx)
	return nil
}

// recordToMove returns the value and the fields of the record variable that s assigns to
// the variable idx of a composite type, whose fields take them one by one.
func (f *plpgsqlFrame) recordToMove(ctx *Context, idx int, s *plpgsql.AssignStmt) (Datum, []catalog.Column) {
	ref, ok := s.Value.(*parser.ColumnRef)
	if !ok || f.isTriggerRow(s.Target) || f.types[idx].Name == "record" || !f.isRecordVar(s.Target) {
		return NullDatum, nil
	}
	name, field, ok := f.resolveColumn(ref)
	if !ok || field != "" {
		return NullDatum, nil
	}
	from, ok := f.lookup(name)
	if !ok || f.types[from].Name != "record" || f.types[from].IsArray || f.values[from].IsNull() {
		return NullDatum, nil
	}
	return f.values[from], f.recordTypes(ctx, ref)
}

// noField is the error for a field that the record variable name does not have.
func (f *plpgsqlFrame) noField(variable, field string) error {
	if err := f.checkAssigned(variable); err != nil {
		return err
	}
	_, name := plpgsql.CutLabel(variable)
	return &ExecError{Code: "42703", Message: fmt.Sprintf("record \"%s\" has no field \"%s\"", name, field)}
}

// checkAssigned refuses a record variable without a value, whose columns are not known.
func (f *plpgsqlFrame) checkAssigned(variable string) error {
	if idx, ok := f.lookup(variable); !ok || f.fieldsOf(variable) != nil || !f.values[idx].IsNull() || f.types[idx].Name != "record" {
		return nil
	}
	_, name := plpgsql.CutLabel(variable)
	return &ExecError{Code: "55000", Message: fmt.Sprintf("record \"%s\" is not assigned yet", name),
		Detail: "The tuple structure of a not-yet-assigned record is indeterminate."}
}

// setField stores v in a field that fieldOf found.
func (f *plpgsqlFrame) setField(ctx *Context, idx, i int, name, field string, typ catalog.Type, v Datum) error {
	whole, err := updateCompositeField(f.values[idx], i, len(f.fieldsOf(name)), fieldText(ctx, typ, v), v.IsNull())
	if err != nil {
		return err
	}
	if err := checkOwnDomain(ctx, whole, f.types[idx]); err != nil {
		return err
	}
	f.values[idx] = whole
	// The field's own binding of a variable filled from a query.
	if sub, ok := f.cell(name, field); ok {
		f.values[sub] = v
	}
	return nil
}

// checkOwnDomain checks v, of which a part has changed, if typ is a domain itself. The
// other parts are not checked again (expanded_record_set_field).
func checkOwnDomain(ctx *Context, v Datum, typ catalog.Type) error {
	if typ.IsArray {
		return nil
	}
	c, err := domainOfType(ctx, typ.Name)
	if c == nil || err != nil {
		return err
	}
	own := *c
	own.parts = false
	return own.check(ctx, v)
}

// assignPart runs an assignment to a part of a variable.
func assignPart(s *plpgsql.PartAssignStmt, frame *plpgsqlFrame, ctx *Context) error {
	frame.bindCatalog(ctx)
	if field := s.Path[0].Field; field != "" && len(s.Path) > 1 && !frame.isTriggerField(s.Target) {
		// A record variable has no type that tells its fields.
		idx, i, typ, err := frame.fieldOf(ctx, s.Target, field, s.Pos())
		if err != nil {
			return frame.asQuery(ctx, s.Value, func() error { return err })
		}
		old := NullDatum
		if whole := frame.values[idx]; !whole.IsNull() {
			vals, nulls, err := recordFields(whole.StringValue(), len(frame.fieldsOf(s.Target)))
			if err != nil {
				return err
			}
			if !nulls[i] {
				old = NewStringDatum(vals[i])
			}
		}
		v, err := withPart(s, field, typ, s.Path[1:], old, frame, ctx)
		if err != nil {
			return err
		}
		return frame.setField(ctx, idx, i, s.Target, field, typ, v)
	}
	idx, ok := frame.lookup(s.Target)
	if !ok {
		return &ExecError{Code: "42703", Pos: s.Pos(), Message: fmt.Sprintf("variable %q does not exist", s.Target)}
	}
	v, err := withPart(s, s.Target, frame.types[idx], s.Path, frame.values[idx], frame, ctx)
	if err != nil {
		return err
	}
	return frame.setVariable(ctx, idx, s.Target, v)
}

func (f *plpgsqlFrame) isTriggerField(name string) bool {
	return f.trig != nil && (strings.HasPrefix(name, "_new_") || strings.HasPrefix(name, "_old_"))
}

// jsonbSubscript evaluates a subscript of jsonb.
func jsonbSubscript(e parser.Expr, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	v, pe, t, err := evalPLpgSQLTyped(e, frame, ctx)
	if err != nil {
		return NullDatum, err
	}
	if pe != nil {
		t = optimizer.ExprType(pe)
	}
	c := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
	to, err := optimizer.JSONBSubscriptType(c, c.TypeOID(t))
	if err != nil {
		return NullDatum, planErrorAsExec(err)
	}
	return plpgsqlAssignCoerce(v, catalog.Type{Name: to}, 0, "array subscript", ctx)
}

// withPart returns old, a value of type typ, with the part at path replaced by the value
// that s assigns.
func withPart(s *plpgsql.PartAssignStmt, name string, typ catalog.Type, path []parser.Indirection, old Datum, frame *plpgsqlFrame, ctx *Context) (Datum, error) {
	part := frame.parts[s]
	if part == nil {
		var err error
		src := frame.exprContext(s.Value)
		if src != nil { // PostgreSQL calls the parameter by the first word of the text
			name = src.query[:max(0, strings.IndexAny(src.query, ".[ "))]
		}
		if part, err = optimizer.NewPart(ctxPlanCatalog(ctx), name, typ, path); err != nil {
			var ee *ExecError
			if err = planErrorAsExec(err); src == nil || !errors.As(err, &ee) {
				return NullDatum, err
			}
			if strings.HasPrefix(ee.Message, "cannot ") {
				ee.Pos, ee.AtStart = -src.shift, true
			} else if !strings.HasPrefix(ee.Message, "hstore ") {
				return NullDatum, err
			}
			return NullDatum, ctx.inErrContext(src, func() error { return ee })
		}
		if frame.parts == nil {
			frame.parts = map[*plpgsql.PartAssignStmt]*optimizer.Part{}
		}
		frame.parts[s] = part
	}
	row := Row{old, NullDatum}
	for i, e := range part.Subscripts {
		typ := part.SubscriptTypes[i]
		if typ.Name == "" {
			v, err := jsonbSubscript(e, frame, ctx)
			var ee *ExecError
			if src := frame.exprContext(e); src != nil && errors.As(err, &ee) && strings.HasPrefix(ee.Message, "subscript type ") {
				ee.Pos, ee.AtStart = e.Pos(), e.Pos() == 0
				return NullDatum, ctx.inErrContext(src, func() error { return ee })
			}
			if err != nil {
				return NullDatum, frame.assignError(ctx, e, typ, err)
			}
			row = append(row, v)
			continue
		}
		v, err := evalPLpgSQLAssigned(e, typ, frame, ctx, false)
		if err == nil {
			v, err = plpgsqlAssignCoerce(v, typ, 0, "array subscript", ctx)
		}
		if err != nil {
			return NullDatum, frame.assignError(ctx, e, typ, err)
		}
		row = append(row, v)
	}
	v, err := evalPLpgSQLAssigned(s.Value, part.Type, frame, ctx, false)
	if err == nil {
		v, err = plpgsqlAssignCoerce(v, part.Type, 0, "field "+name, ctx)
	}
	if err != nil {
		return NullDatum, frame.assignError(ctx, s.Value, part.Type, err)
	}
	row[1] = v
	out, err := evalExpr(part.Store, row, ctx)
	if err != nil {
		return NullDatum, err
	}
	if c, err := domainOfType(ctx, typ.Name); err != nil || c != nil && c.base.IsArray {
		if err == nil { // the domain has the length of the elements
			out, _, err = coerceDomains(ctx, out, typ, false, 0)
		}
		return out, err
	}
	return out, checkOwnDomain(ctx, out, typ)
}
