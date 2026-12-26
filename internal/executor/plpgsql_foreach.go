package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/pl/plpgsql"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// executeForeach is exec_stmt_foreach_a.
func executeForeach(s *plpgsql.ForeachStmt, r *catalog.Routine, frame *plpgsqlFrame, ctx *Context) (Datum, controlFlow, error) {
	fail := func(code, format string, args ...any) (Datum, controlFlow, error) {
		return Datum{}, flowNone, &ExecError{Code: code, Message: fmt.Sprintf(format, args...)}
	}
	v, pe, from, err := evalPLpgSQLTyped(s.Array, frame, ctx)
	if err != nil {
		return Datum{}, flowNone, err
	}
	if pe != nil {
		from = optimizer.ExprType(pe)
	}
	var anonymous []catalog.Column // the columns of rows without a type
	if a, ok := s.Array.(*parser.ArrayConstructorExpr); ok && len(a.Elements) > 0 {
		anonymous = frame.recordTypes(ctx, a.Elements[0])
	}
	if v.IsNull() {
		return fail("22004", "FOREACH expression must not be null")
	}
	elem := from
	elem.Name, elem.IsArray = strings.TrimSuffix(from.Name, "[]"), false
	if !from.IsArray && elem.Name == from.Name {
		return fail("42804", "FOREACH expression must yield an array, not type %s", typeBE(ctx, from))
	}
	delim := array.ElemDelim(elem.Name)
	value, perr := array.Parse(v.StringValue(), delim)
	if perr != nil {
		return fail(perr.Code, "%s", perr.Message)
	}
	if s.Slice > len(value.Dims) {
		return fail("2202E", "slice dimension (%d) is out of the valid range 0..%d", s.Slice, len(value.Dims))
	}
	target := catalog.Type{}
	if len(s.Targets) == 1 && !frame.isRecordVar(s.Targets[0]) {
		idx, _ := frame.lookup(s.Targets[0])
		target = frame.types[idx]
	}
	isArray := target.IsArray || strings.HasSuffix(target.Name, "[]")
	switch {
	case s.Slice > 0 && !isArray:
		return fail("42804", "FOREACH ... SLICE loop variable must be of an array type")
	case s.Slice == 0 && isArray:
		return fail("42804", "FOREACH loop variable must not be of an array type")
	}

	size, keep := 1, len(value.Dims)-s.Slice
	for _, n := range value.Dims[keep:] {
		size *= n
	}
	found := false
	for at := 0; at < len(value.Elems); at += size {
		found = true
		item, typ := NullDatum, elem
		if s.Slice > 0 {
			sub := array.Value{Dims: value.Dims[keep:], Lower: value.Lower[keep:], Elems: value.Elems[at : at+size]}
			item, typ = NewStringDatum(sub.Text(delim)), from
		} else if e := value.Elems[at]; !e.Null {
			if item, err = typedFieldInput(ctx, elem, e.Text, 0); err != nil {
				return Datum{}, flowNone, err
			}
		}
		if err := frame.assignItem(ctx, s.Targets, item, typ, anonymous); err != nil {
			return Datum{}, flowNone, err
		}
		res, flow, err := executePLpgSQLStmtList(s.Body, r, frame, ctx)
		if err != nil {
			return res, flow, err
		}
		if leave, out := frame.loopFlow(s.Label, flow); leave {
			frame.found = true
			return res, out, nil
		}
	}
	frame.found = found
	return Datum{}, flowNone, nil
}

// assignItem is exec_assign_value for a value of a type: a composite one is assigned to a
// record or to a list of variables column by column.
func (f *plpgsqlFrame) assignItem(ctx *Context, targets []string, v Datum, typ catalog.Type, anonymous []catalog.Column) error {
	if len(targets) == 1 && !f.isRecordVar(targets[0]) {
		idx, _ := f.lookup(targets[0])
		v, err := assignQueryValue(ctx, v, typ, f.types[idx], targets[0])
		if err != nil {
			return err
		}
		return f.setVariable(ctx, idx, targets[0], v)
	}
	fields := catalog.RowTypeColumns(ctxPlanCatalog(ctx), typ)
	if typ.Name == "record" {
		fields = anonymous
	}
	if fields == nil {
		return &ExecError{Code: "42804", Message: "cannot assign non-composite value to a record variable"}
	}
	row, schema := make(Row, len(fields)), make(optimizer.Schema, len(fields))
	var vals []string
	var nulls []bool
	if !v.IsNull() {
		var err error
		if vals, nulls, err = recordFields(v.StringValue(), len(fields)); err != nil {
			return err
		}
	}
	for i, c := range fields {
		row[i], schema[i] = NullDatum, optimizer.SchemaColumn{Name: c.Name, Type: c.Type}
		if vals != nil && !nulls[i] {
			var err error
			if row[i], err = typedFieldInput(ctx, c.Type, vals[i], 0); err != nil {
				return err
			}
		}
	}
	row, schema, err := f.assignQueryRow(ctx, targets, row, schema)
	if err != nil {
		return err
	}
	if len(targets) == 1 {
		bindRecordRowComposite(targets[0], row, schema, f, ctx)
		if v.IsNull() {
			idx, _ := f.lookup(targets[0])
			f.values[idx] = NullDatum
		}
		return nil
	}
	for i, name := range targets {
		idx, _ := f.lookup(name)
		if err := f.setVariable(ctx, idx, name, row[i]); err != nil {
			return err
		}
	}
	return nil
}

func typeBE(ctx *Context, t catalog.Type) string {
	c := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
	return c.FormatTypeBE(c.TypeOID(t))
}
