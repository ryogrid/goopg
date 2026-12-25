package testport

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_IndexConcurrentlyWrites changes a table and a partitioned table while
// their indexes are built with CONCURRENTLY. No row may be missing in an index.
func TestPort_IndexConcurrentlyWrites(t *testing.T) {
	for _, n := range hotNodes(t) {
		t.Run(n.Name(), func(t *testing.T) { indexConcurrentlyWrites(t, n) })
	}
}

// deadlock reports one with a transaction that writes to two tables: PostgreSQL
// takes ShareLock on all partitions too (ReindexPartitions).
func deadlock(err error) bool { return err != nil && strings.Contains(err.Error(), "deadlock detected") }

func indexConcurrentlyWrites(t *testing.T, n *tapnode.Node) {
	do := func(sql string) string { return n.SafePSQL("postgres", sql) }
	// Without autovacuum no TID is used again: this is about rows that are missing.
	do(`CREATE TABLE h (id int, a int, b int, c int) WITH (autovacuum_enabled = off);
		CREATE TABLE p (id int, a int, b int, c int) PARTITION BY HASH (id);
		CREATE TABLE p0 PARTITION OF p FOR VALUES WITH (MODULUS 2, REMAINDER 0) WITH (autovacuum_enabled = off);
		CREATE TABLE p1 PARTITION OF p FOR VALUES WITH (MODULUS 2, REMAINDER 1) PARTITION BY RANGE (id);
		CREATE TABLE p1a PARTITION OF p1 FOR VALUES FROM (0) TO (30000) WITH (autovacuum_enabled = off);
		CREATE TABLE p1b PARTITION OF p1 DEFAULT WITH (autovacuum_enabled = off);
		INSERT INTO h SELECT g, g % 100, g % 7, 0 FROM generate_series(1, 60000) g; INSERT INTO p SELECT * FROM h;
		CREATE INDEX ha ON h (a); CREATE UNIQUE INDEX hid ON h (id); CREATE INDEX pa ON p (a); CREATE UNIQUE INDEX pid ON p (id)`)
	files := func() string {
		return do("SELECT string_agg(relname || relfilenode, ' ' ORDER BY relname) FROM pg_class WHERE relkind = 'i' AND relnamespace = 'public'::regnamespace")
	}
	for round, c := range []struct{ build, moved string }{
		{"CREATE INDEX CONCURRENTLY hb ON h (b)", ""},
		{"CREATE UNIQUE INDEX CONCURRENTLY hu ON h (id, a)", ""},
		{"CREATE INDEX CONCURRENTLY hp ON h (a) WHERE b < 3", ""},
		{"REINDEX INDEX CONCURRENTLY ha", "ha"},
		{"REINDEX INDEX CONCURRENTLY hid", "hid"},
		{"REINDEX TABLE CONCURRENTLY h", "ha hb hid hp hu"},
		{"REINDEX INDEX CONCURRENTLY pa", "p0_a_idx p1a_a_idx p1b_a_idx"},
		{"REINDEX INDEX CONCURRENTLY pid", "p0_id_idx p1a_id_idx p1b_id_idx"},
		{"REINDEX TABLE CONCURRENTLY p", "p0_a_idx p0_id_idx p1a_a_idx p1a_id_idx p1b_a_idx p1b_id_idx"},
		{"REINDEX SCHEMA CONCURRENTLY public", "ha hb hid hp hu p0_a_idx p0_id_idx p1a_a_idx p1a_id_idx p1b_a_idx p1b_id_idx"},
		{"REINDEX DATABASE CONCURRENTLY postgres", "ha hb hid hp hu p0_a_idx p0_id_idx p1a_a_idx p1a_id_idx p1b_a_idx p1b_id_idx"},
	} {
		before := files()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					id := 1000000*(round+1) + 100000*w + i*10
					var sql strings.Builder
					// Two tables in one transaction, in either order.
					sql.WriteString("BEGIN;")
					for k := range 2 {
						tab := []string{"h", "p"}[(k+w)%2]
						fmt.Fprintf(&sql, `INSERT INTO %s SELECT g, g %% 100, g %% 7, 0 FROM generate_series(%d, %d) g;
							UPDATE %[1]s SET a = a + 1 WHERE id = %[2]d + 1; UPDATE %[1]s SET c = c + 1 WHERE id = %[2]d + 2; DELETE FROM %[1]s WHERE id = %[2]d + 3;`, tab, id, id+9)
					}
					sql.WriteString("COMMIT")
					if out, err := n.PSQL("postgres", sql.String()); err != nil && !deadlock(err) {
						t.Errorf("%s: %v %s", c.build, err, out)
						return
					}
				}
			}()
		}
		_, err := n.PSQL("postgres", c.build)
		for try := 0; deadlock(err) && try < 20; try++ {
			_, err = n.PSQL("postgres", c.build)
		}
		close(stop)
		wg.Wait()
		if err != nil {
			t.Errorf("%s: %v", c.build, err)
		}
		var moved []string
		old := strings.Fields(before)
		for _, f := range strings.Fields(files()) {
			if name := strings.TrimRight(f, "0123456789"); strings.Contains(before+" ", name) && !slices.Contains(old, f) {
				moved = append(moved, name)
			}
		}
		if got := strings.Join(moved, " "); got != c.moved {
			t.Errorf("%s rebuilt %q, want %q", c.build, got, c.moved)
		}
		for _, cond := range []string{"a = 3", "b = 1", "id > 900000", "a < 20 AND b < 3"} {
			checkHotIndex(t, n, do, c.build, "id", cond)
			checkHotIndex(t, n, func(sql string) string {
				return do(strings.NewReplacer("FROM h ", "FROM p ", "h::text", "p::text").Replace(sql))
			}, c.build, "id", cond)
		}
		if n.Flavor() == tapnode.Goopg {
			if out, err := n.PSQL("postgres", "SELECT bt_index_check(oid, true) FROM pg_class WHERE relkind = 'i' AND relnamespace = 'public'::regnamespace"); err != nil {
				t.Errorf("%s: %v %s", c.build, err, out)
			}
		}
		if bad := do("SELECT indexrelid::regclass FROM pg_index WHERE indrelid > 16383 AND NOT (indisvalid AND indisready)"); bad != "" {
			t.Errorf("%s: not valid: %s", c.build, strings.Fields(bad))
		}
		if got, want := do("SELECT (SELECT count(*) FROM pg_partition_tree('pa')), (SELECT count(*) FROM pg_partition_tree('pid'))"), "5|5"; got != want {
			t.Errorf("%s: partition trees %s, want %s", c.build, got, want)
		}
		if t.Failed() {
			return
		}
	}
}

