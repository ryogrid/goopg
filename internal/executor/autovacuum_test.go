package executor

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// testAutovacuumWorker works in the database of ctx. did gets what it does, and
// log its messages.
func testAutovacuumWorker(ctx *Context, did *[]string, log *bytes.Buffer) *AutovacuumWorker {
	return &AutovacuumWorker{
		NewContext: func() *Context {
			c := NewContext()
			c.Pool, c.TxnMgr, c.Catalog, c.VM, c.FSM, c.MultiXact = ctx.Pool, ctx.TxnMgr, ctx.Catalog, ctx.VM, ctx.FSM, ctx.MultiXact
			c.GetSetting, c.CurrentDatabaseOid = ctx.GetSetting, ctx.CurrentDatabaseOid
			return c
		},
		Name:    "db",
		Log:     slog.New(slog.NewTextHandler(log, nil)),
		Claim:   func(uint32, bool) (func(), bool) { return func() {}, true },
		Balance: func(bool) {},
		Sharing: func() int { return 1 },
		Activity: func(q string) {
			if q != "" {
				*did = append(*did, q)
			}
		},
	}
}

func runAutovacuum(t *testing.T, ctx *Context) (did []string) {
	t.Helper()
	var log bytes.Buffer
	if err := testAutovacuumWorker(ctx, &did, &log).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "ERROR") {
		t.Fatal(log.String())
	}
	return did
}

// relation_needs_vacanalyze.
func TestAutovacuumNeeds(t *testing.T) {
	settings := map[string]string{}
	ctx := &Context{Catalog: catalog.NewInMemory(), CurrentDatabaseOid: 16998, GetSetting: func(n string) (string, bool) {
		v, ok := settings[n]
		return v, ok
	}}
	for _, c := range []struct {
		name           string
		st             relStatCounters
		set            map[string]string
		opts           func(*catalog.Table)
		vacuum, analys bool
	}{
		{name: "at the thresholds", st: relStatCounters{deltaDead: 250, insSinceVacuum: 1200, changedTuples: 150}},
		{name: "over them", st: relStatCounters{deltaDead: 251, changedTuples: 151}, vacuum: true, analys: true},
		{name: "inserts", st: relStatCounters{insSinceVacuum: 1201}, vacuum: true},
		{name: "inserts off", st: relStatCounters{insSinceVacuum: 1 << 30}, set: map[string]string{"autovacuum_vacuum_insert_threshold": "-1"}},
		{name: "inserts off for the table", st: relStatCounters{insSinceVacuum: 1 << 30},
			opts: func(t *catalog.Table) {
				t.AutovacuumVacuumInsertThreshold, t.AutovacuumVacuumInsertThresholdSet = -1, true
			}},
		{name: "settings", st: relStatCounters{deltaDead: 6, changedTuples: 4}, vacuum: true, analys: true,
			set: map[string]string{"autovacuum_vacuum_threshold": "5", "autovacuum_vacuum_scale_factor": "0", "autovacuum_analyze_threshold": "3", "autovacuum_analyze_scale_factor": "0"}},
		{name: "reloptions", st: relStatCounters{deltaDead: 6, changedTuples: 4}, vacuum: true, analys: true,
			opts: func(t *catalog.Table) {
				t.AutovacuumVacuumThreshold, t.AutovacuumVacuumThresholdSet = 5, true
				t.AutovacuumVacuumScaleFactor, t.AutovacuumVacuumScaleFactorSet = 0, true
				t.AutovacuumAnalyzeThreshold, t.AutovacuumAnalyzeThresholdSet = 3, true
				t.AutovacuumAnalyzeScaleFactor, t.AutovacuumAnalyzeScaleFactorSet = 0, true
			}},
		{name: "maximum", st: relStatCounters{deltaDead: 11}, set: map[string]string{"autovacuum_vacuum_max_threshold": "10"}, vacuum: true},
		{name: "no maximum for the table", st: relStatCounters{deltaDead: 11}, set: map[string]string{"autovacuum_vacuum_max_threshold": "10"},
			opts: func(t *catalog.Table) { t.AutovacuumVacuumMaxThreshold, t.AutovacuumVacuumMaxThresholdSet = -1, true }},
		{name: "disabled for the table", st: relStatCounters{deltaDead: 1 << 30, changedTuples: 1 << 30},
			opts: func(t *catalog.Table) { t.AutovacuumEnabledSet = true }},
		{name: "autovacuum off", st: relStatCounters{deltaDead: 1 << 30}, set: map[string]string{"autovacuum": "off"}},
		{name: "track_counts off", st: relStatCounters{deltaDead: 1 << 30}, set: map[string]string{"track_counts": "off"}},
	} {
		tbl := &catalog.Table{OID: 77, Name: "t", Stats: &catalog.TableStats{RowCount: 1000, Pages: 10, Analyzed: true}}
		if c.opts != nil {
			c.opts(tbl)
		}
		clear(settings)
		for k, v := range c.set {
			settings[k] = v
		}
		key := relKey(ctx, tbl.OID)
		relStats.mu.Lock()
		st := c.st
		relStats.shared[key] = &st
		relStats.mu.Unlock()
		if got := AutovacuumNeeds(ctx, tbl, FrozenIDs{}); got.Vacuum != c.vacuum || got.Analyze != c.analys || got.Wraparound {
			t.Errorf("%s: %+v", c.name, got)
		}
		relStats.dropTable(key)
	}
}

// A table at risk of wraparound is vacuumed although autovacuum is off for it,
// which autovacuum_freeze_max_age of the table can bring forward.
func TestAutovacuumForWraparound(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	ctx.TxnMgr.SetNextXID(200_001_000)
	tbl := &catalog.Table{OID: 78, AutovacuumEnabledSet: true}
	if need := AutovacuumNeeds(ctx, tbl, FrozenIDs{XID: 3}); !need.Vacuum || !need.Wraparound || need.Analyze {
		t.Errorf("an old table: %+v", need)
	}
	if need := AutovacuumNeeds(ctx, tbl, FrozenIDs{XID: 200_000_000}); need != (AutovacuumNeed{}) {
		t.Errorf("a new table: %+v", need)
	}
	tbl.AutovacuumFreezeMaxAge, tbl.AutovacuumFreezeMaxAgeSet = 500, true
	if need := AutovacuumNeeds(ctx, tbl, FrozenIDs{XID: 200_000_000}); !need.Wraparound {
		t.Errorf("a new table with a limit of its own: %+v", need)
	}
}

func bloatedTable(t *testing.T, ctx *Context, name, with string) (*catalog.Table, storage.RelFileNode) {
	t.Helper()
	for _, q := range []string{
		"CREATE TABLE " + name + " (id int, v text) " + with,
		"INSERT INTO " + name + " SELECT g, 'row-' || g FROM generate_series(1, 1500) g",
		"CREATE INDEX " + name + "_id ON " + name + " (id)",
		"DELETE FROM " + name,
	} {
		runSQL(t, ctx, q)
	}
	commitTx(t, ctx)
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Name: name})
	if !ok {
		t.Fatal("no table " + name)
	}
	return tbl, ctx.Catalog.RelFileNode(tbl)
}

// A worker leaves a table that somebody else works on, and gives up one that
// somebody else waits for.
func TestAutovacuumGivesWay(t *testing.T) {
	ctx, cleanup := newVMFixture(t)
	defer cleanup()
	_, rel := bloatedTable(t, ctx, "avw", "")
	var did []string
	var log bytes.Buffer
	w := testAutovacuumWorker(ctx, &did, &log)

	release := vacuum.LockRelationForVacuum(rel)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	release()
	if !strings.Contains(log.String(), `skipping vacuum of \"avw\" --- lock not available`) {
		t.Errorf("a busy table: %s", log.String())
	}

	// The cost of a page is such that the worker sleeps before each.
	ctx.GetSetting = func(name string) (string, bool) {
		v, ok := map[string]string{"autovacuum_vacuum_cost_delay": "100", "autovacuum_vacuum_cost_limit": "1", "deadlock_timeout": "50"}[name]
		return v, ok
	}
	log.Reset()
	done := make(chan error)
	go func() { done <- w.Run(context.Background()) }()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	vacuum.LockRelationForVacuum(rel)()
	waited := time.Since(start)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "canceling autovacuum task") || !strings.Contains(log.String(), `automatic vacuum of table \"db.public.avw\"`) {
		t.Errorf("log: %s", log.String())
	}
	if waited > 2*time.Second {
		t.Errorf("waited for %v", waited)
	}
}

// VACUUM (INDEX_CLEANUP off), or vacuum_index_cleanup, leaves the index and the
// dead items; vacuum_truncate of the table comes before the setting.
func TestVacuumReloptions(t *testing.T) {
	storage.SetHeapLinePointerLifecycle(true)
	defer storage.SetHeapLinePointerLifecycle(false)
	for _, c := range []struct {
		name, with, cmd string
		dead, truncated bool
	}{
		{"vr1", "", "VACUUM vr1", false, true},
		{"vr2", "WITH (vacuum_index_cleanup = off)", "VACUUM vr2", true, true},
		{"vr3", "WITH (vacuum_index_cleanup = off)", "VACUUM (INDEX_CLEANUP on) vr3", false, true},
		{"vr4", "", "VACUUM (INDEX_CLEANUP off) vr4", true, true},
		{"vr5", "WITH (vacuum_truncate = off)", "VACUUM vr5", false, false},
		{"vr6", "WITH (vacuum_truncate = off)", "VACUUM (TRUNCATE on) vr6", false, true},
		{"vr7", "WITH (vacuum_truncate = on)", "VACUUM (TRUNCATE off) vr7", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cleanup := newVMFixture(t)
			defer cleanup()
			_, rel := bloatedTable(t, ctx, c.name, c.with)
			beginTx(t, ctx)
			runSQL(t, ctx, c.cmd)
			dead, _ := countHeapLPDead(t, ctx, c.name)
			// Pages with dead items are not empty.
			if c.dead && dead == 0 || !c.dead && dead != 0 {
				t.Errorf("%d dead items", dead)
			}
			if n, _ := ctx.Pool.NBlocks(rel); !c.dead && (n == 0) != c.truncated {
				t.Errorf("%d pages left", n)
			}
		})
	}
}
