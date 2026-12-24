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
	"a tree of which one foreign partition is left is that foreign table here, so the server does more": {
		`SELECT o, o.tableoid::regclass, i.line FROM o LEFT JOIN i USING (id) WHERE id = 102`,
		`SELECT o.*, i.qty FROM o JOIN i USING (id) WHERE id = 102 AND line = 2 FOR UPDATE OF o`,
		`SELECT a.note, b.cust, c.note FROM o a JOIN o b USING (id) LEFT JOIN o c USING (id) WHERE id = 105 AND a.note = 'o105'`,
		`SELECT cust, count(*), max(note) FROM o WHERE id > 100 AND id < 120 GROUP BY cust ORDER BY 1`,
		`SELECT o.note, x.c FROM o JOIN (SELECT id, count(*) AS c FROM i GROUP BY id) x USING (id) WHERE id = 7`,
	},
	"the tables of USING are read whole": {
		`DELETE FROM o USING i WHERE o.id = 104 AND i.id = o.id RETURNING o`,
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
