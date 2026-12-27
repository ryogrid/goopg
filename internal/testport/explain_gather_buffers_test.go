package testport

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

type bufferNode struct {
	Type        string  `json:"Node Type"`
	Relation    string  `json:"Relation Name"`
	Launched    int     `json:"Workers Launched"`
	Hit         int64   `json:"Shared Hit Blocks"`
	Read        int64   `json:"Shared Read Blocks"`
	TempRead    int64   `json:"Temp Read Blocks"`
	TempWritten int64   `json:"Temp Written Blocks"`
	Loops       float64 `json:"Actual Loops"`
	Workers     []struct {
		Hit  int64 `json:"Shared Hit Blocks"`
		Read int64 `json:"Shared Read Blocks"`
	}
	Plans []bufferNode
}

// TestPort_ExplainGatherBuffers looks at the blocks of nodes below a Gather: they are
// those of all participants, a node has those of its children, and what another session
// reads at the same time is not among them.
func TestPort_ExplainGatherBuffers(t *testing.T) {
	for _, n := range hotNodes(t) {
		t.Run(n.Name(), func(t *testing.T) { explainGatherBuffers(t, n) })
	}
}

func explainGatherBuffers(t *testing.T, n *tapnode.Node) {
	n.SafePSQL("postgres", `CREATE TABLE f (id int, k int, a int, pad text);
		INSERT INTO f SELECT i, i % 1000, i % 97, repeat('p', 200) FROM generate_series(1, 60000) i;
		CREATE TABLE d (k int, pad text); INSERT INTO d SELECT i, repeat('q', 300) FROM generate_series(0, 2999) i;
		CREATE TABLE noise AS SELECT * FROM f`)
	n.SafePSQL("postgres", "VACUUM ANALYZE f, d, noise")
	pages := func(rel string) int64 {
		v, err := strconv.ParseInt(strings.TrimSpace(n.SafePSQL("postgres", "SELECT pg_relation_size('"+rel+"') / 8192")), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	size := map[string]int64{"f": pages("f"), "d": pages("d")}

	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := n.PSQL("postgres", "SET max_parallel_workers_per_gather = 0; SELECT count(pad) FROM noise"); err != nil {
				done <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	const settings = `SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SET min_parallel_table_scan_size = 0; SET max_parallel_workers_per_gather = 2; `
	byWorkers := false
	for _, c := range []struct {
		name, set, query string
		temp             bool
	}{
		{name: "scan", query: "SELECT count(pad) FROM f WHERE a = 3"},
		{name: "hash join", query: "SELECT count(f.pad), count(d.pad) FROM f JOIN d USING (k)"},
		{name: "hash join of private tables", set: "SET enable_parallel_hash = off;", query: "SELECT count(f.pad), count(d.pad) FROM f JOIN d USING (k)"},
		{name: "sort on disk", set: "SET work_mem = '64kB';", query: "SELECT count(*) FROM (SELECT id, pad FROM f ORDER BY pad, id OFFSET 0) x", temp: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := n.SafePSQL("postgres", settings+c.set+"EXPLAIN (ANALYZE, BUFFERS, VERBOSE, FORMAT JSON) "+c.query)
			var plans []struct{ Plan bufferNode }
			if err := json.Unmarshal([]byte(out), &plans); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			launched, temp := 0, false
			var walk func(p bufferNode, below bool)
			walk = func(p bufferNode, below bool) {
				launched += p.Launched
				all := p.Hit + p.Read
				var kids int64
				for _, k := range p.Plans {
					kids += k.Hit + k.Read
					walk(k, below || p.Launched > 0)
				}
				if all < kids {
					t.Errorf("%s has %d blocks, its children have %d", p.Type, all, kids)
				}
				if want, ok := size[p.Relation]; ok && strings.Contains(p.Type, "Seq Scan") {
					// Each participant reads d for a hash table of its own.
					if p.Relation == "d" && all%want != 0 || p.Relation == "f" && all != want {
						t.Errorf("scan of %s has %d blocks, the table has %d", p.Relation, all, want)
					}
				}
				var workers int64
				for _, w := range p.Workers {
					workers += w.Hit + w.Read
				}
				if workers > all {
					t.Errorf("the workers of %s have %d blocks, all participants %d", p.Type, workers, all)
				}
				// The leader can be the only one that finds pages, but not each time.
				if below && p.Relation == "f" && workers > 0 {
					byWorkers = true
				}
				if below && p.Type == "Sort" {
					temp = p.TempRead > 0 && p.TempWritten > 0
				}
			}
			walk(plans[0].Plan, false)
			if launched == 0 {
				t.Errorf("no parallel plan")
			}
			if temp != c.temp {
				t.Errorf("blocks of temporary files below the Gather: %v", temp)
			}
			if t.Failed() {
				t.Log(out)
			}
		})
	}
	if !byWorkers {
		t.Error("no scan has blocks of its workers")
	}
}
