package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// routineType is the type of a parameter or result of a routine as goopg keeps
// it: the bare name, and the OID of a type whose name does not tell it. The name
// of a user-defined type may change, and may mean another type in a session with
// another search_path.
func routineType(ctx *Context, t parser.ColumnType) (catalog.Type, uint32) {
	typ := catalog.Type{Name: routineArgTypeName(t), Args: append([]int64(nil), t.Args...)}
	if oid := charTypeOID(t); oid != 0 || t.Name == "" || t.Schema == "" && parsefunc.IsBuiltinType(strings.ToLower(t.Name)) {
		return typ, oid
	}
	named := catalog.Type{Name: t.Name, IsArray: t.IsArray}
	if t.Schema != "" {
		named.Name = t.Schema + "." + t.Name
	}
	oid := parsefunc.NewCatalog(ctxPlanCatalog(ctx)).TypeOID(named)
	if oid < catalog.FirstUserOID {
		return typ, 0
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if _, array, ok := im.LookupTableByRowTypeOID(oid); ok && !array {
			typ.RowTypeOID = oid
		}
	}
	return typ, oid
}
