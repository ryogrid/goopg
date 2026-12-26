package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// loweredExpr is an expression of the body that later evaluations in the same call can use:
// operators over constants and variables of built-in types.
type loweredExpr struct {
	expr optimizer.Expr
	refs []loweredRef
	ops  []parser.OpCode
}

type loweredRef struct {
	name string
	v    *plVariable
	cell *parser.ColumnRef // of a record's field, without v
	slot int
	typ  string
}

// cacheAfter is the number of expressions a call evaluates before it keeps any, so that
// functions without loops do not pay for it.
const cacheAfter = 16

// lowered is lowerPLpgSQLExpr with the cache.
func (f *plpgsqlFrame) lowered(e parser.Expr) (optimizer.Expr, error) {
	if f == nil {
		return lowerPLpgSQLExpr(e, f)
	}
	if l := f.loweredExprs[e]; l != nil && f.stillValid(l) {
		return l.expr, nil
	}
	n, err := lowerPLpgSQLExpr(e, f)
	if f.evaluated++; err != nil || f.evaluated <= cacheAfter {
		return n, err
	}
	switch e.(type) {
	case *parser.BinaryOp, *parser.CastExpr:
	default: // others are cheap to lower, or not kept
		return n, nil
	}
	l := &loweredExpr{expr: n}
	if f.collect(e, l) && f.stillValid(l) {
		if f.loweredExprs == nil {
			f.loweredExprs = map[parser.Expr]*loweredExpr{}
		}
		f.loweredExprs[e] = l
	}
	return n, nil
}

// stillValid checks what lowering depended on: names can mean another variable, and casts
// and operators can have been created since.
func (f *plpgsqlFrame) stillValid(l *loweredExpr) bool {
	for _, r := range l.refs {
		if r.cell != nil {
			if slot, ok := f.recordCell(r.cell); !ok || slot != r.slot {
				return false
			}
		} else if f.variable(r.name) != r.v || r.v.slot != r.slot {
			return false
		}
		if f.types[r.slot].Name != r.typ || f.types[r.slot].IsArray || f.collations[r.slot] != "" {
			return false
		}
	}
	for _, op := range l.ops {
		if f.overloaded(op) {
			return false
		}
	}
	return !optimizer.HasUserCasts(f.cat)
}

// collect notes the variables and operators of e, and reports false for an expression whose
// lowered form has a value in it or needs more of the catalog.
func (f *plpgsqlFrame) collect(e parser.Expr, l *loweredExpr) bool {
	switch x := e.(type) {
	case *parser.IntegerConst, *parser.NumericConst, *parser.StringConst, *parser.BooleanConst, *parser.NullConst:
		return true
	case *parser.UnaryOp:
		l.ops = append(l.ops, x.Op)
		return f.collect(x.Operand, l)
	case *parser.BinaryOp:
		l.ops = append(l.ops, x.Op)
		return f.collect(x.Left, l) && f.collect(x.Right, l)
	case *parser.CastExpr:
		// A literal is read when it is lowered. The name of a built-in type means it in
		// every search path.
		if lowersToConst(x.Operand) || x.Type.Schema != "" || len(x.Typmods) > 0 || !builtinCell(x.Type.Name) {
			return false
		}
		return f.collect(x.Operand, l)
	case *parser.ColumnRef:
		r := loweredRef{name: x.Column}
		if x.Table != "" {
			slot, ok := f.recordCell(x)
			if !ok {
				return false
			}
			r.cell, r.slot = x, slot
		} else if r.v = f.variable(x.Column); r.v == nil { // FOUND
			return false
		} else {
			r.slot = r.v.slot
		}
		name := f.types[r.slot].Name
		if !builtinCell(name) {
			return false
		}
		r.typ = name
		l.refs = append(l.refs, r)
		return true
	}
	return false
}

// recordCell is the slot of a field of a variable of type record, if it has a value and
// the type of the field is a built-in one.
func (f *plpgsqlFrame) recordCell(x *parser.ColumnRef) (int, bool) {
	if x.Schema != "" || f.isTriggerRow(x.Table) {
		return 0, false
	}
	name, field, ok := f.resolveColumn(x)
	if !ok || field == "" {
		return 0, false
	}
	return f.fieldCell(f.variable(name), field)
}

func (f *plpgsqlFrame) fieldCell(v *plVariable, field string) (int, bool) {
	if v == nil || f.types[v.slot].Name != "record" || f.types[v.slot].IsArray || f.values[v.slot].IsNull() {
		return 0, false
	}
	slot, ok := v.cells[field]
	if !ok {
		return 0, false
	}
	t := f.types[slot]
	return slot, !t.IsArray && builtinCell(t.Name)
}

// builtinCell reports the name of a built-in type.
func builtinCell(name string) bool {
	return name == "text" || catalog.TypeNameToOID(name) != catalog.OIDText
}

// lowersToConst reports an expression without variables.
func lowersToConst(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.UnaryOp:
		return lowersToConst(x.Operand)
	case *parser.BinaryOp:
		return lowersToConst(x.Left) && lowersToConst(x.Right)
	case *parser.CastExpr:
		return lowersToConst(x.Operand)
	case *parser.ColumnRef:
		return false
	}
	return true
}
