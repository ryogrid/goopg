package postmaster

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestPostgresFdwSublinks filters foreign tables and partitions with sublinks that
// are evaluated here. The plans are compared with their costs; the order in which
// estimates are asked for does not matter.
func TestPostgresFdwSublinks(t *testing.T) {
	width := regexp.MustCompile(` width=\d+`)
	runFdwScriptTest(t, "testdata/postgres_fdw_sublinks", nil, func(reply string) string {
		var estimates, rest []string
		for _, l := range strings.Split(width.ReplaceAllString(tidyFdwPartitionwise(reply), ""), "\n") {
			if strings.Contains(l, ": EXPLAIN SELECT ") {
				estimates = append(estimates, l)
			} else {
				rest = append(rest, l)
			}
		}
		slices.Sort(estimates)
		return strings.Join(append(estimates, rest...), "\n")
	})
}
