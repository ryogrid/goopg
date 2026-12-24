package postmaster

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fdwPartitionwiseDiffers is like fdwScanDiffers.
var fdwPartitionwiseDiffers = differs(map[string][]string{
	"a subquery is not pulled up below an outer join, so that its partitions are not seen": {
		`CREATE TEMP TABLE f AS SELECT count(*), sum(a.id) AS a, sum(b.id) AS b FROM (SELECT * FROM o WHERE cust < 3) a FULL JOIN (SELECT * FROM i WHERE qty < 3) b ON a.id = b.id`,
	},
	"tableoid is not asked of the server, so the join that can make it null stays here": {
		`CREATE TEMP TABLE w AS SELECT o.tableoid::regclass AS o, i.tableoid::regclass AS i FROM o LEFT JOIN i ON o.id = i.id AND i.line = 1 WHERE o.cust = 4`,
	},
	"the only partition that is left has its columns in another order, and its condition is not sent": {
		`\plan SELECT o.note, i.qty FROM o JOIN i ON o.id = i.id WHERE o.id = 101 AND i.line = 1`,
	},
	"both partitions of i are read before o": {
		`SELECT o.id, i.qty FROM o JOIN i ON o.id = i.id WHERE o.cust = 3 AND i.line = 1 AND o.id < 30 ORDER BY 1 FOR UPDATE OF o`,
	},
})

var fdwRelationNumberRE = regexp.MustCompile(`\br\d+\b`)

// TestPostgresFdwPartitionwise joins partitioned tables whose partitions are
// foreign tables of two servers and a local table.
func TestPostgresFdwPartitionwise(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_partitionwise", fdwPartitionwiseDiffers, tidyFdwRelationNumbers)
}

// TestPostgresFdwPartitionwiseAggregate groups such tables.
func TestPostgresFdwPartitionwiseAggregate(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_partitionwise_agg", nil, tidyFdwRelationNumbers)
}

func tidyFdwRelationNumbers(reply string) string {
	lines := strings.Split(reply, "\n")
	for i, l := range lines {
		// The numbers of partitions in the range table are others here.
		names := map[string]string{}
		lines[i] = fdwRelationNumberRE.ReplaceAllStringFunc(l, func(r string) string {
			if names[r] == "" {
				names[r] = fmt.Sprintf("r#%d", len(names)+1)
			}
			return names[r]
		})
	}
	return tidyFdwPartitionwise(withoutScanOrder(strings.Join(lines, "\n")))
}

// tidyFdwPartitionwise leaves out in which order the scans start, the
// transactions (ANALYZE has one for all partitions), and the ctid that a row mark reads in PostgreSQL.
func tidyFdwPartitionwise(reply string) string {
	var scans, rest []string
	for _, l := range strings.Split(reply, "\n") {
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
