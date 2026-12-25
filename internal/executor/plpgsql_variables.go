package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// plVariable is a parameter or a variable of a PL/pgSQL function. Its slots in the frame
// stay the same for the whole call.
type plVariable struct {
	slot  int
	param bool
	// fields are those of a composite value.
	fields []catalog.CompositeField
	// cells are the slots with the fields of a row that a query gave, by name; slots are
	// all that were made for them.
	cells map[string]int
	slots []int
}

func (f *plpgsqlFrame) newSlot(typ catalog.Type, value Datum) int {
	f.types = append(f.types, normalizeCatalogType(typ))
	f.values = append(f.values, value)
	return len(f.values) - 1
}

func (f *plpgsqlFrame) newVariable(typ catalog.Type, value Datum) *plVariable {
	return &plVariable{slot: f.newSlot(typ, value)}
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
	v.fields, v.cells = nil, nil
	return v
}

// shown is a name with the variable that it meant before.
type shown struct {
	name   string
	before *plVariable
}

// show makes v the variable of a name.
func (f *plpgsqlFrame) show(name string, v *plVariable) shown {
	before := f.names[name]
	if before != nil && before.param && f.hiddenParams[name] == nil {
		if f.hiddenParams == nil {
			f.hiddenParams = map[string]*plVariable{}
		}
		f.hiddenParams[name] = before
	}
	f.names[name] = v
	return shown{name, before}
}

// hide undoes calls of show.
func (f *plpgsqlFrame) hide(names []shown) {
	for i := len(names) - 1; i >= 0; i-- {
		if s := names[i]; s.before != nil {
			f.names[s.name] = s.before
		} else {
			delete(f.names, s.name)
		}
	}
}

// declare evaluates a declaration and shows its variable.
func (f *plpgsqlFrame) declare(d *plpgsql.Declaration, ctx *Context) (shown, error) {
	typ, value, err := f.initialValue(d, ctx)
	if err != nil {
		return shown{}, err
	}
	v := f.local(d, typ, value)
	if err := f.noteNotNull(d, v.slot); err != nil {
		return shown{}, err
	}
	v.fields = fieldsOfType(ctx, typ)
	return f.show(d.Name, v), nil
}

// fieldsOf are the fields of the composite variable name.
func (f *plpgsqlFrame) fieldsOf(name string) []catalog.CompositeField {
	if v := f.names[name]; v != nil {
		return v.fields
	}
	return nil
}

// cell finds the slot with a field of a record variable or of a trigger's row.
func (f *plpgsqlFrame) cell(name, field string) (int, bool) {
	if v := f.names[name]; v != nil {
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
	v := f.names[strings.TrimSpace(name)]
	return v != nil && (len(v.fields) > 0 || f.types[v.slot].Name == "record" ||
		f.cat != nil && len(catalog.RowTypeColumns(f.cat, f.types[v.slot])) > 0)
}

// bindRecordRowComposite binds a query result row to a record/composite PL/pgSQL
// variable. It (1) sets the cells used for field access (r.a), (2) binds the
// variable itself to a single `(c0,c1,…)` composite Datum, and (3) records its
// field schema, so that `r.field` reads, `r.field := …` field assignment, and
// `r::text` reassembly all observe the row. M0118-0008 (plpgsql-toast assign3/4/5/6).
func bindRecordRowComposite(name string, row Row, schema optimizer.Schema, frame *plpgsqlFrame, ctx *Context) {
	v := frame.names[name]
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
}
