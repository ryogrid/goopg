package misc

import (
	"fmt"
	"strconv"
	"strings"
)

// MostStackKB is the limit of max_stack_depth with a stack of 8 MB: that less
// STACK_DEPTH_SLOP.
const MostStackKB = 7680

// StackKB is a value of max_stack_depth, "2MB" or "100kB", in kB.
func StackKB(value string) int {
	unit := 1
	for _, u := range []struct {
		name string
		size int
	}{{"kB", 1}, {"MB", 1 << 10}, {"GB", 1 << 20}, {"TB", 1 << 30}} {
		if strings.HasSuffix(value, u.name) {
			value, unit = strings.TrimSuffix(value, u.name), u.size
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return n * unit
}

func checkMaxStackDepth(value string) error {
	if kb := StackKB(value); kb > MostStackKB {
		return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter \"max_stack_depth\": %d", kb),
			Detail: fmt.Sprintf("\"max_stack_depth\" must not exceed %dkB.", MostStackKB),
			Hint:   "Increase the platform's stack depth limit via \"ulimit -s\" or local equivalent."}
	}
	return nil
}
