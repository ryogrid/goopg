package executor

import (
	"strings"
	"testing"
)

// TestAlterTableSetSchemaMovesDependents pins ALTER TABLE … SET SCHEMA moving
// the table together with its index, owned sequence, row type and constraints
// (AlterTableNamespaceInternal: AlterRelationNamespaceInternal,
// AlterIndexNamespaces, AlterSeqNamespaces, AlterTypeNamespaceInternal,
// AlterConstraintNamespaces). M0149-0053c found only the table moving and the
// move lost at a restart; owner work fixed both (the restart was checked by a
// fresh-cluster probe on 2026-12-30, which this fixture cannot do; the probe
// also saw the row type in public — the fixture has no pg_type).
func TestAlterTableSetSchemaMovesDependents(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, ddl := range []string{
		`CREATE SCHEMA sch1`,
		`CREATE TABLE sch1.t5 (id serial PRIMARY KEY, v int CHECK (v > 0))`,
		`INSERT INTO sch1.t5 (v) VALUES (1)`,
		`ALTER TABLE sch1.t5 SET SCHEMA public`,
	} {
		if err := runDDL(t, ctx, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	for _, c := range []struct{ q, want string }{
		{`SELECT relname, relnamespace::regnamespace::text FROM pg_class WHERE relname IN ('t5', 't5_pkey', 't5_id_seq') ORDER BY 1`, "t5|public;t5_id_seq|public;t5_pkey|public"},
		{`SELECT conname, connamespace::regnamespace::text FROM pg_constraint WHERE conrelid = 'public.t5'::regclass AND contype IN ('p', 'c') ORDER BY 1`, "t5_pkey|public;t5_v_check|public"},
		{`SELECT id, v FROM public.t5`, "1|1"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
