package executor

import (
	"strconv"

	"github.com/goopg/goopg/internal/utils/misc"
)

// Go ends the process when a goroutine has 1 GB of stack, so what recurses over a value
// or a statement of the user counts its levels. The limits are the depths that
// PostgreSQL 18.3 reaches with the same max_stack_depth: its stack in bytes for a level.
const (
	jsonLevelBytes  = 96  // parse_object, parse_array
	jsonbLevelBytes = 144 // convertJsonbValue
)

const (
	minStackBytes     = 100 << 10  // the smallest max_stack_depth
	defaultStackBytes = 2048 << 10 // what the postmaster sets
)

// stackAllows is check_stack_depth at a level of a recursion of which PostgreSQL needs
// levelBytes for each.
func stackAllows(ctx *Context, level, levelBytes int) bool {
	need := level * levelBytes
	return need <= minStackBytes || need <= maxStackBytes(ctx)
}

func maxStackBytes(ctx *Context) int {
	if ctx != nil && ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting("max_stack_depth"); ok {
			if kb := misc.StackKB(v); kb > 0 {
				return kb << 10
			}
		}
	}
	return defaultStackBytes
}

func stackDepthError(ctx *Context) *ExecError {
	return &ExecError{Code: "54001", Message: "stack depth limit exceeded",
		Hint: "Increase the configuration parameter \"max_stack_depth\" (currently " + strconv.Itoa(maxStackBytes(ctx)>>10) +
			"kB), after ensuring the platform's stack depth limit is adequate."}
}
