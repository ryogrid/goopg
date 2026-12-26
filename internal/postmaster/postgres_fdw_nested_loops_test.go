package postmaster

import (
	"regexp"
	"strings"
	"testing"
)

// TestPostgresFdwNestedLoops reads foreign tables and partitions as inner sides of
// nested loops, once for each outer row. The number of remote statements is not
// compared: also in PostgreSQL it depends on when the asynchronous scans answer.
func TestPostgresFdwNestedLoops(t *testing.T) {
	remote := regexp.MustCompile(`(?m)^(s[12]: .*|\(\d+ times\))(\n|$)`)
	runFdwScriptTest(t, "testdata/postgres_fdw_nested_loops", nil, func(reply string) string {
		// A line of the remote log at the end leaves its line break, or not.
		return strings.TrimRight(remote.ReplaceAllString(tidyFdwPartitionwise(reply), ""), "\n")
	})
}
