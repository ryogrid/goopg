package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// UncommittedEnums are the enum types and labels that the transaction in progress
// made, by OID (uncommitted_enum_types and uncommitted_enum_values, pg_enum.c).
// Such a label must not get into a table: it can be rolled back without the row.
// The labels of a type of the same transaction are safe, except with savepoints.
type UncommittedEnums struct {
	types, labels map[uint32]bool
}

func (ctx *Context) uncommittedEnums() *UncommittedEnums {
	if ctx.UncommittedEnums == nil {
		ctx.UncommittedEnums = &UncommittedEnums{types: map[uint32]bool{}, labels: map[uint32]bool{}}
	}
	return ctx.UncommittedEnums
}

func (ctx *Context) xactNestLevel() int {
	if s, ok := ctx.Session.(interface{ NestLevel() int }); ok {
		return s.NestLevel()
	}
	return 1
}

// noteCreatedEnum is what EnumValuesCreate does for a new type.
func (ctx *Context) noteCreatedEnum(oid uint32) {
	if ctx.Session != nil && ctx.Session.TracksDDLUndo() && ctx.xactNestLevel() == 1 {
		ctx.uncommittedEnums().types[oid] = true
	}
}

// noteEnumLabel is what AddEnumLabel does for a new label.
func (ctx *Context) noteEnumLabel(typeOID, oid uint32) {
	if ctx.Session == nil || !ctx.Session.TracksDDLUndo() {
		return
	}
	if u := ctx.uncommittedEnums(); ctx.xactNestLevel() > 1 || !u.types[typeOID] {
		u.labels[oid] = true
	}
}

// checkSafeEnumUse is check_safe_enum_use (enum.c). pos is 0 where PostgreSQL
// reports no position.
func checkSafeEnumUse(ctx *Context, et *catalog.EnumType, v catalog.EnumValue, pos int) error {
	if ctx == nil || ctx.UncommittedEnums == nil || !ctx.UncommittedEnums.labels[v.OID] {
		return nil
	}
	return &ExecError{
		Code: "55P04", Pos: pos,
		Message: fmt.Sprintf("unsafe use of new value \"%s\" of enum type %s", v.Label, enumDisplayName(ctx, et)),
		Hint:    "New enum values must be committed before they can be used.",
	}
}

// enumDisplayName is format_type_be of the type.
func enumDisplayName(ctx *Context, et *catalog.EnumType) string {
	return typeDisplay(ctx, &recordColumn{typ: catalog.Type{Name: et.Name}, oid: et.OID})
}
