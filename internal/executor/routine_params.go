package executor

import "github.com/goopg/goopg/internal/parser"

// checkParameterDefaults is what interpret_function_parameter_list (functioncmds.c) says
// about the order of the parameters of a new routine.
func checkParameterDefaults(args []parser.FunctionArg, procedure bool) error {
	variadic, defaults := false, false
	for _, a := range args {
		fail := func(message string) error { return &ExecError{Code: "42P13", Pos: a.Pos(), Message: message} }
		input := a.Mode != parser.FuncArgOut
		if variadic && input {
			return fail("VARIADIC parameter must be the last input parameter")
		}
		if variadic && procedure {
			return fail("VARIADIC parameter must be the last parameter")
		}
		variadic = variadic || a.Mode == parser.FuncArgVariadic
		switch {
		case a.Default != nil && !input:
			return fail("only input parameters can have default values")
		case a.Default != nil:
			defaults = true
		case defaults && input:
			return fail("input parameters after one with a default value must also have defaults")
		case defaults && procedure:
			return fail("procedure OUT parameters cannot appear after one with a default value")
		}
	}
	return nil
}
