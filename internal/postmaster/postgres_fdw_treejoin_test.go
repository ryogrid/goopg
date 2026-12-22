package postmaster

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fdwTreeJoinDiffers is like fdwScanDiffers.
var fdwTreeJoinDiffers = differs(map[string][]string{
	"a join that returns or compares a virtual column is not pushed down": {
		`\plan SELECT v.a, o.b FROM v JOIN o ON v.w = o.a + 10`,
		`\plan SELECT v.v, count(*), sum(o.w) FROM v JOIN o ON v.a = o.a GROUP BY v.v ORDER BY v.v`,
		`UPDATE v SET s = o.b FROM o WHERE v.a = o.a AND v.w = 11 RETURNING v.v, v.w, o.b`,
	},
})

var fdwScanLineRE = regexp.MustCompile(`^s\d: (DECLARE|FETCH|CLOSE|DEALLOCATE) |^\(\d+ times\)`)

// TestPostgresFdwTreeJoin joins partitioned and inherited targets of UPDATE and
// DELETE with foreign tables, and foreign tables that have virtual columns. The
// joined tables are read once for each member here, so the scans are not
// compared, nor how often a row that has several partners is deleted.
func TestPostgresFdwTreeJoin(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_treejoin", fdwTreeJoinDiffers, func(reply string) string {
		var out []string
		for _, l := range strings.Split(tidyFdwDMLJoin(reply), "\n") {
			if !fdwScanLineRE.MatchString(l) && (strings.HasPrefix(l, "=") || !slices.Contains(out, l)) {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	})
}
