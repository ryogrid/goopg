package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// toastTable is catalog.LookupToastTable.
func toastTable(cat catalog.Catalog, schema, name string) (*catalog.Table, bool) {
	return catalog.LookupToastTable(cat, parser.ObjectName{Schema: schema, Name: name})
}

// noTarget is the error for the target of a DML statement that is no table.
func noTarget(cat catalog.Catalog, rv parser.RangeVar) *PlanError {
	if t, ok := toastTable(cat, rv.Schema, rv.Name); ok { // CheckValidResultRel
		return &PlanError{Code: "42809", Message: fmt.Sprintf("cannot change TOAST relation %q", t.Name)}
	}
	return &PlanError{Pos: rv.Pos(), Code: "42P01",
		Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: rv.Schema, Name: rv.Name})}
}
