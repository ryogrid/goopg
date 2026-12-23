package optimizer

import "strings"

// NumericMath tells whether sqrt, exp, ln, log or power (also as ^) of args is
// the function of numeric. Each exists for float8 too, the preferred type: only
// a numeric argument without a float selects numeric. log(b, x) exists for
// numeric alone.
func NumericMath(name string, args []Expr) bool {
	numeric := strings.EqualFold(name, "log") && len(args) == 2
	for _, a := range args {
		switch strings.ToLower(exprType(a).Name) {
		case "numeric", "decimal":
			numeric = true
		case "float8", "float4", "real", "double precision", "double", "float":
			return false
		}
	}
	return numeric
}
