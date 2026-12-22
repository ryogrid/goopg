package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/parser"
)

// withDefaultArgs adds the default expressions of the parameters that a call of
// a user-defined function leaves out (parse_func.c, add_function_defaults).
func withDefaultArgs(rs *catalog.Routines, name parser.ObjectName, args []parser.Expr) ([]parser.Expr, error) {
	_, defaults := rs.SelectByArity(name, len(args))
	if len(defaults) == 0 {
		return args, nil
	}
	stmts, err := parser.Parse("SELECT " + strings.Join(defaults, ", "))
	if err != nil {
		return nil, err
	}
	out := append([]parser.Expr(nil), args...)
	for _, t := range stmts[0].(*parser.SelectStmt).Targets {
		out = append(out, t.Expr)
	}
	return out, nil
}

// expandsAsUserSRF reports whether a call of r in a select list makes a row for
// each result. A set-returning C function of a library that is not built into
// goopg has no results to expand.
func expandsAsUserSRF(r *catalog.Routine) bool {
	if !r.ReturnsSet {
		return false
	}
	switch strings.ToLower(r.Language) {
	case "sql", "plpgsql":
		return true
	case "c":
		m, ok := extension.FindModule(r.Probin)
		return ok && m.Symbols != nil
	}
	return false
}
