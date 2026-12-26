package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

type panickingCatalog struct{ catalog.Catalog }

func (panickingCatalog) LookupTable(parser.ObjectName, ...uint32) (*catalog.Table, bool) {
	panic("no such luck")
}

// A panic in planning is an error of the statement, not the end of the session.
func TestPlannerPanicIsAnError(t *testing.T) {
	cat := panickingCatalog{pgbenchCatalog(t)}
	stmt := parseOne(t, "SELECT aid FROM pgbench_accounts")
	check := func(what string, err error) {
		t.Helper()
		pe, ok := err.(*PlanError)
		if !ok || pe.Code != "XX000" || pe.Message != "no such luck" {
			t.Errorf("%s: error %v, want XX000: no such luck", what, err)
		}
	}
	_, err := Plan(stmt, cat)
	check("Plan", err)
	_, err = PlanSchemaOnly(stmt.(*parser.SelectStmt), cat)
	check("PlanSchemaOnly", err)
}
