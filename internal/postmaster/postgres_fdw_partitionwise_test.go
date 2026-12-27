package postmaster

import (
	"slices"
	"strings"
	"testing"
)

// fdwPartitionwiseDiffers is like fdwScanDiffers.
var fdwPartitionwiseDiffers = differs(map[string][]string{
	"tableoid is not asked of the server, so the join that can make it null stays here": {
		`CREATE TEMP TABLE w AS SELECT o.tableoid::regclass AS o, i.tableoid::regclass AS i FROM o LEFT JOIN i ON o.id = i.id AND i.line = 1 WHERE o.cust = 4`,
	},
})

// TestPostgresFdwPartitionwise joins partitioned tables whose partitions are
// foreign tables of two servers and a local table.
func TestPostgresFdwPartitionwise(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_partitionwise", fdwPartitionwiseDiffers, tidyFdwPartitionwise)
}

// TestPostgresFdwPartitionwiseAggregate groups such tables.
func TestPostgresFdwPartitionwiseAggregate(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_partitionwise_agg", nil, tidyFdwPartitionwise)
}

// tidyFdwPartitionwise leaves out in which order the scans start, the
// transactions (ANALYZE has one for all partitions), and the ctid that a row mark reads in PostgreSQL.
func tidyFdwPartitionwise(reply string) string {
	var scans, rest []string
	for _, l := range strings.Split(withoutScanOrder(reply), "\n") {
		l = strings.ReplaceAll(l, ", ctid FROM", " FROM")
		if before, sql, ok := strings.Cut(l, " CURSOR FOR "); ok && strings.Contains(before, "DECLARE ") {
			server, _, _ := strings.Cut(before, ":")
			scans = append(scans, server+": "+sql)
		} else if !strings.Contains(l, ": START TRANSACTION ") && !strings.HasSuffix(l, " TRANSACTION") {
			rest = append(rest, l)
		}
	}
	slices.Sort(scans)
	return strings.Join(append(scans, rest...), "\n")
}
