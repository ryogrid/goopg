package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// ErrorObject names the object an error is about: the fields s, t, c, d and n
// of an ErrorResponse.
type ErrorObject struct {
	Schema, Table, Column, DataType, Constraint string
}

// aboutTable is errtable.
func (e *ExecError) aboutTable(tbl *catalog.Table) *ExecError {
	if tbl != nil {
		e.Schema, e.Table = schemaOfTable(tbl), tbl.Name
	}
	return e
}

// aboutColumn is errtablecolname.
func (e *ExecError) aboutColumn(tbl *catalog.Table, column string) *ExecError {
	e.aboutTable(tbl).Column = column
	return e
}

// aboutConstraint is errtableconstraint.
func (e *ExecError) aboutConstraint(tbl *catalog.Table, constraint string) *ExecError {
	e.aboutTable(tbl).Constraint = constraint
	return e
}

// aboutDomain is errdatatype, and errdomainconstraint with a constraint.
func (e *ExecError) aboutDomain(ctx *Context, d *catalog.Domain, constraint string) *ExecError {
	e.DataType, e.Constraint = d.Name, constraint
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		e.Schema = im.SchemaNameForOID(d.EffectiveTypeNamespace())
	}
	return e
}

func schemaOfTable(tbl *catalog.Table) string {
	if tbl.Temp && tbl.TempOwner != "" {
		return catalog.TempNamespaceName(tbl.TempOwner)
	}
	if tbl.Schema == "" {
		return "public"
	}
	return strings.ToLower(tbl.Schema)
}
