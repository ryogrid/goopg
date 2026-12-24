package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// generatedAlwaysError is the 428C9 of rewriteTargetListIU for a value that a
// column does not take, or nil.
func generatedAlwaysError(c *catalog.Column, message string) *PlanError {
	switch {
	case c.Dropped:
	case c.GeneratedAlways:
		return &PlanError{Code: "428C9", Message: fmt.Sprintf(message, c.Name),
			Detail: fmt.Sprintf("Column \"%s\" is a generated column.", c.Name)}
	case c.IdentityColumn && c.IdentityAlways:
		return &PlanError{Code: "428C9", Message: fmt.Sprintf(message, c.Name),
			Detail: fmt.Sprintf("Column \"%s\" is an identity column defined as GENERATED ALWAYS.", c.Name)}
	}
	return nil
}

// insertsDefault reports whether the column gets its default whatever the
// INSERT has for it, or the error for a value that it does not take.
func insertsDefault(c *catalog.Column, override parser.OverridingKind) (bool, error) {
	if c.IdentityColumn && !c.GeneratedAlways {
		switch override {
		case parser.OverridingUserValue:
			return true, nil
		case parser.OverridingSystemValue:
			return false, nil
		}
	}
	if err := generatedAlwaysError(c, "cannot insert a non-DEFAULT value into column \"%s\""); err != nil {
		if !c.GeneratedAlways {
			err.Hint = "Use OVERRIDING SYSTEM VALUE to override."
		}
		return false, err
	}
	return false, nil
}

// updatesGenerated is the error of an assignment to a column that can only be
// updated to DEFAULT.
func updatesGenerated(c *catalog.Column) error {
	if err := generatedAlwaysError(c, "column \"%s\" can only be updated to DEFAULT"); err != nil {
		return err
	}
	return nil
}

// defaultAssignments returns a SET list with the defaults of rel, the relation
// that the statement names, in place of DEFAULT. The list itself stays: the
// statement can be planned again.
func defaultAssignments(set []parser.UpdateAssign, rel *catalog.Table, cat catalog.Catalog) ([]parser.UpdateAssign, error) {
	out := slices.Clone(set)
	for i := range out {
		a := &out[i]
		row, _ := a.Expr.(*parser.RowExpr)
		if f, ok := a.Expr.(*parser.FuncCall); ok && len(a.Columns) > 0 && f.Name.Schema == "" && f.Name.Name == "row" && len(f.Args) > 0 {
			row = parser.NewRowExpr(f.Pos(), f.Args) // ROW(...)
			a.Expr = row
		}
		for j, to := range a.Targets() {
			c, ok := cat.LookupColumn(rel, to.Column)
			if !ok {
				return set, nil // the analyzer or planner reports it
			}
			value := a.Expr
			if len(a.Columns) > 0 && row != nil {
				if j >= len(row.Elems) {
					break
				}
				value = row.Elems[j]
			}
			if _, ok := value.(*parser.DefaultMarker); !ok {
				if err := updatesGenerated(&rel.Columns[c.Ordinal]); err != nil {
					return nil, err
				}
				continue
			}
			if to.Path != nil {
				return nil, defaultInPart(to.Path, to.Pos)
			}
			def := defaultMarkerReplacement(cat, rel, c.Ordinal)
			if len(a.Columns) == 0 {
				a.Expr = def
				continue
			}
			if a.Expr == set[i].Expr {
				copied := *row
				copied.Elems = slices.Clone(row.Elems)
				row = &copied
				a.Expr = row
			}
			row.Elems[j] = def
		}
	}
	return out, nil
}

// checkAssignedBelow is the check of defaultAssignments for the columns that a
// view shows: what the view assigns is a value for them, also its own default.
func (d *dmlTarget) checkAssignedBelow(set []parser.UpdateAssign, cat catalog.Catalog) error {
	if d.proxy == nil {
		return nil
	}
	for _, name := range assignedColumns(set) {
		if c, ok := cat.LookupColumn(d.proxy, name); ok {
			if err := updatesGenerated(&d.tbl.Columns[c.Ordinal]); err != nil {
				return err
			}
		}
	}
	return nil
}

// viewDefault is the default that a view gives to the column ord of the table
// below, or nil. For the table it is a value like any other.
func viewDefault(defaults map[int]parser.Expr, base *catalog.Table, ord int, override parser.OverridingKind) (parser.Expr, error) {
	def := defaults[ord]
	if def == nil {
		return nil, nil
	}
	if own, err := insertsDefault(&base.Columns[ord], override); own || err != nil {
		return nil, err
	}
	return def, nil
}
