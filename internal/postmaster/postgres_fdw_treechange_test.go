package postmaster

import (
	"regexp"
	"strings"
	"testing"
)

// fdwTreeChangeDiffers is like fdwScanDiffers.
var fdwTreeChangeDiffers = differs(map[string][]string{
	"ANALYZE has one transaction for all partitions": {`ANALYZE p`},
	"a literal gets its type for the first row, for local tables too": {`UPDATE p SET id = 'abc'`},
	"refused before the scans start":                                   {`UPDATE p SET n = 1 WHERE CURRENT OF c`},
})

// TestPostgresFdwTreeChange runs UPDATE and DELETE of partitioned and inherited
// tables with foreign and local members in turn, with the order of the rows, of
// the triggers and of the remote commands.
func TestPostgresFdwTreeChange(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_treechange", fdwTreeChangeDiffers, func(reply string) string {
		// An append here ends one scan before the next.
		reply = regexp.MustCompile(`(?m)^s\d: CLOSE c\d+$\n?`).ReplaceAllString(reply, "")
		return strings.TrimSuffix(reply, "\n")
	})
}
