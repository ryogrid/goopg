package postmaster

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq/client"
)

const fdwPartitionFile = "testdata/postgres_fdw_partition.txt"

// fdwPartitionDiffers is like fdwScanDiffers. What the server stores is the same.
var fdwPartitionDiffers = differs(map[string][]string{
	"refused before the scan starts": {`UPDATE pt SET b = 'c' WHERE CURRENT OF c`, `UPDATE bar SET f2 = NULL WHERE CURRENT OF c`},
	"a scan below an append reads all columns": {
		`SELECT tableoid::regclass, * FROM bar ORDER BY 1, 2`, `FETCH c`,
	},
	"notices and errors about partitions have no context, for local tables too": {
		"\\copy tr FROM STDIN | 1\tcopy | 2\tcopy",
		"\\copy tr FROM STDIN | 2\tcopy",
	},
	"the columns added to identify rows do not count in the width of a table without statistics, so the join has its sides exchanged": {
		`UPDATE parent SET b = parent.b || remt2.b FROM remt2 WHERE parent.a = remt2.a RETURNING *`,
	},
	"a trigger with transition tables is refused when it should fire (P14-17)": {`UPDATE bar SET f2 = f2 + 1`, `UPDATE tt SET b = b + 1 WHERE b = 0`},
	"EXPLAIN has other properties, for local tables too": {
		`EXPLAIN (COSTS OFF, FORMAT JSON) DELETE FROM pt WHERE a > 1`,
	},
})

// TestPostgresFdwPartition runs testdata/postgres_fdw_partition.sql; see
// TestPostgresFdwScan for how to record it.
func TestPostgresFdwPartition(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	remote := startRemote(t, localInstallBin(t))
	setup, err := os.ReadFile("testdata/postgres_fdw_partition_remote.sql")
	if err != nil {
		t.Fatal(err)
	}
	remote.Exec(t, string(setup))
	addr := ""
	if oracle != "" {
		addr = startFdwOracle(t, oracle)
	} else {
		addr = startFdwCluster(t)
	}
	l := connectLocal(t, addr)
	l.conn.SetNoticeHandler(func(f *client.Fields) { l.notices = append(l.notices, fieldsText(f)) })
	createServer(l, remote.Port(), "s1", "", false)
	l.must("SET timezone = 'UTC'")
	steps := runFdwScript(t, l, remote, "testdata/postgres_fdw_partition.sql")
	// Prepared statements are numbered through the session, so a difference in
	// one step would show in all that follow.
	for i := range steps {
		names := map[string]string{}
		steps[i].reply = regexp.MustCompile(`pgsql_fdw_prep_\d+`).ReplaceAllStringFunc(steps[i].reply, func(name string) string {
			if names[name] == "" {
				names[name] = fmt.Sprintf("prep%d", len(names)+1)
			}
			return names[name]
		})
	}
	if oracle != "" {
		if err := os.WriteFile(fdwPartitionFile, []byte(formatFdwSteps(steps)), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	compareFdwStepsAs(t, steps, fdwPartitionFile, fdwPartitionDiffers, withoutScanOrder)
}

// withoutScanOrder leaves out of a reply when cursors are opened, read and
// closed, and statements deallocated: an append here ends one scan before the
// next.
// ORDER BY is not pushed into an append.
func withoutScanOrder(reply string) string {
	var first, rest []string
	for _, l := range strings.Split(reply, "\n") {
		_, cmd, _ := strings.Cut(strings.TrimSpace(l), ": ")
		switch {
		case strings.HasPrefix(cmd, "DECLARE "):
			l, _, _ = strings.Cut(l, " ORDER BY ")
			first = append(first, l)
		case strings.HasPrefix(cmd, "CLOSE "), strings.HasPrefix(cmd, "FETCH "), strings.HasPrefix(cmd, "DEALLOCATE prep"):
		default:
			rest = append(rest, l)
		}
	}
	return strings.Join(append(first, rest...), "\n")
}
