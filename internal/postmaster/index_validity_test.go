package postmaster

// pg_index.indisvalid (M0148-0001c3a8a).
//
//   - A failed CREATE INDEX CONCURRENTLY leaves its index behind, INVALID and
//     not ready (DefineIndex commits the catalog entry before the build); the
//     planner never uses it, and REINDEX INDEX makes it valid again.
//   - A partitioned CREATE INDEX attaches a partition's matching index, an
//     invalid one included, and is then invalid itself (invalidate_parent).
//   - An index created ON ONLY a partitioned table with partitions starts
//     invalid; ALTER INDEX … ATTACH PARTITION validates it once every
//     partition has a valid attached index (validatePartitionedIndex).
//   - A failed REINDEX INDEX CONCURRENTLY leaves an invalid `<index>_ccnew`.
// The scenarios are regress indexing's parted_isvalid / parted_replica and
// create_index's concur_reindex_tab4.

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/initdb"
)

func TestIndexValidity(t *testing.T) {
	dir := t.TempDir()
	if err := initdb.Init(initdb.Options{DataDir: dir}); err != nil {
		t.Fatalf("initdb.Init: %v", err)
	}
	ctx := context.Background()
	s := startDBIDRestartServer(t, dir)
	defer s.close(t)
	db := s.open(t, "postgres")
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()

	exec := func(q string, wantErr string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, q)
		switch {
		case wantErr == "" && err != nil:
			t.Fatalf("%s: %v", q, err)
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Fatalf("%s: err = %v, want %q", q, err, wantErr)
		}
	}
	validity := func(like string) string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT indexrelid::regclass::text, indisvalid, coalesce(inhparent::regclass::text, '')
			FROM pg_index idx LEFT JOIN pg_inherits inh ON idx.indexrelid = inh.inhrelid
			WHERE indexrelid::regclass::text LIKE $1 ORDER BY indexrelid::regclass::text COLLATE "C"`, like)
		if err != nil {
			t.Fatalf("validity query: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name, parent string
			var valid bool
			if err := rows.Scan(&name, &valid, &parent); err != nil {
				t.Fatal(err)
			}
			v := "f"
			if valid {
				v = "t"
			}
			out = append(out, name+"|"+v+"|"+parent)
		}
		return strings.Join(out, "\n")
	}

	// A failed concurrent build leaves an invalid, unused index.
	exec("CREATE TABLE z (a int, b int)", "")
	exec("INSERT INTO z VALUES (1, 0), (2, 1)", "")
	exec("CREATE INDEX CONCURRENTLY z_i ON z ((a / b))", "division by zero")
	var valid, ready bool
	if err := conn.QueryRowContext(ctx, "SELECT indisvalid, indisready FROM pg_index WHERE indexrelid = 'z_i'::regclass").Scan(&valid, &ready); err != nil {
		t.Fatalf("z_i after failed CIC: %v", err)
	}
	if valid || ready {
		t.Fatalf("z_i: indisvalid=%v indisready=%v, want false/false", valid, ready)
	}
	exec("SET enable_seqscan = off", "")
	if plan := explainLines(t, ctx, conn, "SELECT * FROM z WHERE a / b = 2"); strings.Contains(plan, "z_i") {
		t.Fatalf("the planner used the invalid index:\n%s", plan)
	}
	exec("UPDATE z SET b = 1 WHERE b = 0", "")
	exec("REINDEX INDEX z_i", "")
	if err := conn.QueryRowContext(ctx, "SELECT indisvalid, indisready FROM pg_index WHERE indexrelid = 'z_i'::regclass").Scan(&valid, &ready); err != nil {
		t.Fatal(err)
	}
	if !valid || !ready {
		t.Fatalf("z_i after REINDEX: indisvalid=%v indisready=%v, want true/true", valid, ready)
	}
	if plan := explainLines(t, ctx, conn, "SELECT * FROM z WHERE a / b = 2 ORDER BY a / b"); !strings.Contains(plan, "z_i") {
		t.Fatalf("the reindexed index is not used:\n%s", plan)
	}
	exec("RESET enable_seqscan", "")

	// indexing.sql parted_isvalid.
	for _, q := range []string{
		"CREATE TABLE parted_isvalid_tab (a int, b int) PARTITION BY RANGE (a)",
		"CREATE TABLE parted_isvalid_tab_1 PARTITION OF parted_isvalid_tab FOR VALUES FROM (1) TO (10) PARTITION BY RANGE (a)",
		"CREATE TABLE parted_isvalid_tab_2 PARTITION OF parted_isvalid_tab FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (a)",
		"CREATE TABLE parted_isvalid_tab_11 PARTITION OF parted_isvalid_tab_1 FOR VALUES FROM (1) TO (5)",
		"CREATE TABLE parted_isvalid_tab_12 PARTITION OF parted_isvalid_tab_1 FOR VALUES FROM (5) TO (10)",
		"INSERT INTO parted_isvalid_tab_11 VALUES (1, 0)",
	} {
		exec(q, "")
	}
	exec("CREATE INDEX CONCURRENTLY parted_isvalid_idx_11 ON parted_isvalid_tab_11 ((a/b))", "division by zero")
	exec("CREATE INDEX parted_isvalid_idx ON parted_isvalid_tab ((a/b))", "")
	if got, want := validity("parted_isvalid%"), strings.Join([]string{
		"parted_isvalid_idx|f|",
		"parted_isvalid_idx_11|f|parted_isvalid_tab_1_expr_idx",
		"parted_isvalid_tab_12_expr_idx|t|parted_isvalid_tab_1_expr_idx",
		"parted_isvalid_tab_1_expr_idx|f|parted_isvalid_idx",
		"parted_isvalid_tab_2_expr_idx|t|parted_isvalid_idx",
	}, "\n"); got != want {
		t.Fatalf("parted_isvalid:\n%s\nwant\n%s", got, want)
	}

	// indexing.sql parted_replica: ON ONLY starts invalid, ATTACH validates.
	for _, q := range []string{
		"CREATE TABLE parted_replica_tab (id int NOT NULL) PARTITION BY RANGE (id)",
		"CREATE TABLE parted_replica_tab_1 PARTITION OF parted_replica_tab FOR VALUES FROM (1) TO (10) PARTITION BY RANGE (id)",
		"CREATE TABLE parted_replica_tab_11 PARTITION OF parted_replica_tab_1 FOR VALUES FROM (1) TO (5)",
		"CREATE UNIQUE INDEX parted_replica_idx ON ONLY parted_replica_tab USING btree (id)",
		"CREATE UNIQUE INDEX parted_replica_idx_1 ON ONLY parted_replica_tab_1 USING btree (id)",
		"CREATE UNIQUE INDEX parted_replica_idx_11 ON parted_replica_tab_11 USING btree (id)",
		"ALTER INDEX parted_replica_idx ATTACH PARTITION parted_replica_idx_1",
	} {
		exec(q, "")
	}
	if got, want := validity("parted_replica%"), "parted_replica_idx|f|\nparted_replica_idx_1|f|parted_replica_idx\nparted_replica_idx_11|t|"; got != want {
		t.Fatalf("parted_replica before the last ATTACH:\n%s\nwant\n%s", got, want)
	}
	exec("ALTER INDEX parted_replica_idx_1 ATTACH PARTITION parted_replica_idx_11", "")
	if got, want := validity("parted_replica%"), "parted_replica_idx|t|\nparted_replica_idx_1|t|parted_replica_idx\nparted_replica_idx_11|t|parted_replica_idx_1"; got != want {
		t.Fatalf("parted_replica after the last ATTACH:\n%s\nwant\n%s", got, want)
	}

	// create_index.sql concur_reindex_tab4: a failed REINDEX CONCURRENTLY
	// leaves `_ccnew`; REINDEX TABLE CONCURRENTLY skips the invalid index.
	exec("CREATE TABLE concur_reindex_tab4 (c1 int)", "")
	exec("INSERT INTO concur_reindex_tab4 VALUES (1), (1), (2)", "")
	exec("CREATE UNIQUE INDEX CONCURRENTLY concur_reindex_ind5 ON concur_reindex_tab4 (c1)", `could not create unique index "concur_reindex_ind5"`)
	exec("REINDEX INDEX CONCURRENTLY concur_reindex_ind5", `could not create unique index "concur_reindex_ind5_ccnew"`)
	if got, want := validity("concur_reindex_ind5%"), "concur_reindex_ind5|f|\nconcur_reindex_ind5_ccnew|f|"; got != want {
		t.Fatalf("concur_reindex_ind5:\n%s\nwant\n%s", got, want)
	}
	exec("DROP INDEX concur_reindex_ind5_ccnew", "")
	exec("DELETE FROM concur_reindex_tab4 WHERE c1 = 1", "")
	exec("REINDEX TABLE CONCURRENTLY concur_reindex_tab4", "")
	if got := validity("concur_reindex_ind5%"); got != "concur_reindex_ind5|f|" {
		t.Fatalf("REINDEX TABLE CONCURRENTLY processed the invalid index: %s", got)
	}
	exec("REINDEX INDEX CONCURRENTLY concur_reindex_ind5", "")
	if got := validity("concur_reindex_ind5%"); got != "concur_reindex_ind5|t|" {
		t.Fatalf("REINDEX INDEX CONCURRENTLY did not validate: %s", got)
	}
}

func explainLines(t *testing.T, ctx context.Context, conn *sql.Conn, q string) string {
	t.Helper()
	return exprIndexExplain(t, ctx, conn, q)
}
