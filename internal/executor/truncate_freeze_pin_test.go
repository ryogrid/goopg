package executor

import (
	"strings"
	"testing"
)

// TestTruncateNewRelfilenodeAndFreezeKeepsXmin pins two physical-parity points
// M0149-0002a listed (fixed by owner work since). Both are PG 18.3 behaviour:
//   - TRUNCATE gives the table a new relfilenode (RelationSetNewRelfilenumber),
//     so pg_class.relfilenode changes;
//   - VACUUM FREEZE marks a tuple HEAP_XMIN_FROZEN and keeps its xmin
//     (heap_prepare_freeze_tuple), so the xmin column is unchanged.
func TestTruncateNewRelfilenodeAndFreezeKeepsXmin(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	one := func(q string) string { return strings.Join(renderRows(runSQL(t, ctx, q)), ";") }
	for _, ddl := range []string{`CREATE TABLE tr (x int)`, `INSERT INTO tr VALUES (1)`} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	before := one(`SELECT relfilenode FROM pg_class WHERE relname = 'tr'`)
	if err := runDDL(t, ctx, `TRUNCATE tr`); err != nil {
		t.Fatal(err)
	}
	if after := one(`SELECT relfilenode FROM pg_class WHERE relname = 'tr'`); after == before || after == "" {
		t.Errorf("relfilenode after TRUNCATE = %q, before %q: PG assigns a new one", after, before)
	}
	if err := runDDL(t, ctx, `INSERT INTO tr VALUES (2)`); err != nil {
		t.Fatal(err)
	}
	xmin := one(`SELECT xmin FROM tr`)
	if err := runDDL(t, ctx, `VACUUM FREEZE tr`); err != nil {
		t.Fatal(err)
	}
	if got := one(`SELECT xmin FROM tr`); got != xmin || got == "2" || got == "" {
		t.Errorf("xmin after VACUUM FREEZE = %q, before %q: PG keeps xmin and sets HEAP_XMIN_FROZEN", got, xmin)
	}
}
