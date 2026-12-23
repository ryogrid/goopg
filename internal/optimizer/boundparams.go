package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
)

// A custom plan is made for the values of the statement's parameters: $n is planned as
// the constant it stands for. The values travel with the catalog that the statement
// is planned with, as the types of the parameters do; without them the plan is generic.

// ParamValues returns the constant that $n stands for, or nil if it has none that can
// be written as one.
type ParamValues func(n, pos int) Expr

// WithParamValues returns cat with the values of the parameters it declares.
func WithParamValues(cat catalog.Catalog, v ParamValues) catalog.Catalog {
	sp, ok := cat.(*catalog.SearchPathCatalog)
	if !ok {
		sp = catalog.WithSearchPath(cat, nil)
	}
	cp := *sp
	cp.ParamValues = v
	return &cp
}

func newParamRef(cat catalog.Catalog, pos, n int) Expr {
	for c := cat; c != nil; {
		if sp, ok := c.(*catalog.SearchPathCatalog); ok {
			if v, ok := sp.ParamValues.(ParamValues); ok && v != nil {
				if e := v(n, pos); e != nil {
					return e
				}
			}
		}
		u, ok := c.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		c = u.Unwrap()
	}
	return &ParamRef{pos: pos, Number: n, Type: paramType(cat, n)}
}

// CachedPlanCost is cached_plan_cost: what the plan with this total cost is charged
// for; planning is charged by the number of relations.
func CachedPlanCost(plan Node, total float64, planning bool, s PlannerSettings) float64 {
	if planning {
		total += 1000 * s.CPUOperatorCost * float64(len(PlanRelations(plan))+1)
	}
	return total
}
