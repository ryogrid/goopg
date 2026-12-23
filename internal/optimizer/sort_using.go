package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkSortUsing looks up the operator of `ORDER BY e USING op` as
// addTargetToSortList does: it has to be the "<" or ">" member of a btree
// operator family. The sort itself knows only the built-in orders.
func checkSortUsing(cat catalog.Catalog, sb parser.SortBy, e Expr) error {
	if sb.UsingOp == "" {
		return checkOrderingType(e, sb.Expr.Pos())
	}
	if cat == nil || ResolveOperator == nil {
		return nil
	}
	schema, name, qualified := strings.Cut(sb.UsingOp, ".")
	if !qualified {
		schema, name = "", sb.UsingOp
	}
	if strings.IndexByte("~!@#^&|`?+-*/%<>=", name[0]) < 0 {
		return nil // int4lt and the like, which older versions of goopg took
	}
	if (name == "<" || name == ">") && (schema == "pg_catalog" || !catalog.UserOperatorNamed(cat, name)) {
		return nil
	}
	r, err := ResolveOperator(cat, sb.UsingPos(), parser.OperatorName{Schema: schema, Name: name}, []Expr{e, e})
	if err != nil {
		return err
	}
	if r.Builtin {
		switch name {
		case "<", ">", "~<~", "~>~", "*<", "*>":
			return nil
		}
	} else if im := catalog.BaseInMemory(cat); im != nil {
		for _, m := range im.ListAmOpMembers() {
			if m.OperOID == r.Call.OID && m.Method == btreeAccessMethod && (m.Strategy == 1 || m.Strategy == 5) {
				return &PlanError{Pos: sb.UsingPos(), Code: "0A000",
					Message: fmt.Sprintf("sorting by the operator class of operator %s is not supported", name)}
			}
		}
	}
	return &PlanError{Pos: sb.UsingPos(), Code: "42809",
		Message: fmt.Sprintf("operator %s is not a valid ordering operator", name),
		Hint:    "Ordering operators must be \"<\" or \">\" members of btree operator families."}
}

const btreeAccessMethod = 403 // BTREE_AM_OID
