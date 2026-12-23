package testport

// Statements that give a table a new file: the old one must stay the table's
// until the commit, and be it again after a rollback or a crash.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

func openDB(t *testing.T, c *cluster.Cluster) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// rewriteState reads a test table by a sequential scan and by both indexes.
func rewriteState(t *testing.T, c *cluster.Cluster, table string) string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SET enable_indexscan = off; SET enable_bitmapscan = off; SET enable_indexonlyscan = off; SELECT count(*) || '/' || coalesce(sum(b), 0) || '/' || coalesce(sum(length(c)), 0) FROM %s`,
		`SET enable_seqscan = off; SELECT count(*) || '/' || coalesce(sum(b), 0) FROM %s WHERE a > 0`,
		`SET enable_seqscan = off; SELECT count(*) || '/' || coalesce(sum(a), 0) FROM %s WHERE b > 0`,
	} {
		res, err := c.PSQL("-Atqc", fmt.Sprintf(q, table))
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %v %s", table, err, res.Stderr)
		}
		out = append(out, strings.TrimSpace(res.Stdout))
	}
	return strings.Join(out, " ")
}

func TestPort_TableRewriteCrash(t *testing.T) {
	c := newRewriteCluster(t, "table-rewrite-crash")
	space := filepath.Join(t.TempDir(), "space")
	if err := os.Mkdir(space, 0o700); err != nil {
		t.Fatal(err)
	}
	mustSQL(t, c, `CREATE TABLESPACE rsp LOCATION '`+space+`'`)
	statements := map[string][]string{
		"truncate":  {`TRUNCATE %s`},
		"type":      {`ALTER TABLE %s ALTER b TYPE bigint USING b + 1`},
		"space":     {`ALTER TABLE %s SET TABLESPACE rsp`},
		"idxspace":  {`ALTER INDEX %s_b SET TABLESPACE rsp`},
		"reindex":   {`REINDEX TABLE %s`},
		"twice":     {`ALTER TABLE %s ALTER b TYPE bigint`, `UPDATE %s SET b = b + 1 WHERE a < 5`, `ALTER TABLE %s ALTER b TYPE int`},
		"savepoint": {`SAVEPOINT s`, `TRUNCATE %s`, `ROLLBACK TO s`, `ALTER TABLE %s ALTER b TYPE bigint`},
		"refill":    {`TRUNCATE %s`, `INSERT INTO %s SELECT g, g, 'n' FROM generate_series(1, 20) g`},
	}
	for _, checkpoint := range []bool{true, false} {
		want := map[string]string{}
		var open []*sql.Tx
		for name, stmts := range statements {
			for _, end := range []string{"commit", "rollback", "open"} {
				table := fmt.Sprintf("r_%s_%s_%t", name, end, checkpoint)
				mustSQL(t, c, `CREATE TABLE `+table+` (a int PRIMARY KEY, b int, c text)`)
				mustSQL(t, c, `CREATE INDEX `+table+`_b ON `+table+` (b)`)
				mustSQL(t, c, `INSERT INTO `+table+` SELECT g, g, repeat('x', g % 10) FROM generate_series(1, 300) g`)
				// A value in the TOAST table, which moves too.
				mustSQL(t, c, `INSERT INTO `+table+` SELECT 1000, 1000, string_agg(md5(g::text), '') FROM generate_series(1, 400) g`)
				before := rewriteState(t, c, table)
				tx, err := openDB(t, c).Begin()
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range stmts {
					if strings.Contains(s, "%s") {
						s = fmt.Sprintf(s, table)
					}
					if _, err := tx.Exec(s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
				switch end {
				case "commit":
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					want[table] = rewriteState(t, c, table)
				case "rollback":
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
					want[table] = before
					if got := rewriteState(t, c, table); got != before {
						t.Errorf("%s after the rollback: %s, want %s", table, got, before)
					}
				default:
					open = append(open, tx)
					want[table] = before
				}
			}
		}
		if checkpoint {
			mustSQL(t, c, `CHECKPOINT`)
		}
		restartAfter(t, c, true)
		for _, tx := range open {
			_ = tx.Rollback()
		}
		check := func(when string) {
			t.Helper()
			for table, state := range want {
				if got := rewriteState(t, c, table); got != state {
					t.Errorf("%s, checkpoint %t, %s: %s, want %s", table, checkpoint, when, got, state)
				}
			}
		}
		check("after a kill")
		restartAfter(t, c, false)
		check("after a clean restart")
	}
}

// relationFiles lists the files of user relations no pg_class row names.
func unownedRelationFiles(t *testing.T, c *cluster.Cluster) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := c.Query(ctx, `SELECT pg_relation_filepath(oid) FROM pg_class WHERE oid >= 16384 AND relfilenode <> 0`)
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{}
	for _, r := range rows {
		owned[r[0]] = true
	}
	var out []string
	number := regexp.MustCompile(`^(\d{5,})(_[a-z]+)?(\.\d+)?$`)
	files, _ := filepath.Glob(filepath.Join(c.DataDir(), "base", "*", "*"))
	for _, f := range files {
		m := number.FindStringSubmatch(filepath.Base(f))
		if m == nil || len(m[1]) == 5 && m[1] < "16384" {
			continue
		}
		rel, _ := filepath.Rel(c.DataDir(), filepath.Join(filepath.Dir(f), m[1]))
		if st, err := os.Stat(f); err == nil && st.Size() > 0 && !owned[rel] {
			out = append(out, rel)
		}
	}
	return out
}

func TestPort_TableRewriteLeavesNoFiles(t *testing.T) {
	c := newRewriteCluster(t, "table-rewrite-files")
	mustSQL(t, c, `CREATE TABLE f (a int PRIMARY KEY, b int, c text)`)
	mustSQL(t, c, `INSERT INTO f SELECT g, g, 'x' FROM generate_series(1, 300) g`)
	mustSQL(t, c, `CREATE MATERIALIZED VIEW fm AS SELECT * FROM f`)
	db := openDB(t, c)
	for _, s := range []string{`TRUNCATE f`, `ALTER TABLE f ALTER b TYPE bigint`, `REFRESH MATERIALIZED VIEW fm`, `REINDEX TABLE f`} {
		for _, end := range []string{"ROLLBACK", "COMMIT"} {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			if end == "COMMIT" {
				err = tx.Commit()
			} else {
				err = tx.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	mustSQL(t, c, `CHECKPOINT`)
	if files := unownedRelationFiles(t, c); len(files) > 0 {
		t.Errorf("files without a relation: %v", files)
	}
}

func TestPort_TableRewriteConcurrentRead(t *testing.T) {
	c := newRewriteCluster(t, "table-rewrite-read")
	mustSQL(t, c, `CREATE TABLE cr (a int PRIMARY KEY, b int)`)
	mustSQL(t, c, `INSERT INTO cr SELECT g, g FROM generate_series(1, 500) g`)
	mustSQL(t, c, `CREATE FUNCTION cr_sum() RETURNS bigint LANGUAGE plpgsql AS 'DECLARE s bigint; BEGIN SELECT sum(b) INTO s FROM cr; RETURN s; END'`)
	writer, reader := openDB(t, c), openDB(t, c)
	reader.SetMaxOpenConns(1)
	if _, err := reader.Exec(`PREPARE p(int) AS SELECT sum(b)::bigint FROM cr WHERE a > $1`); err != nil {
		t.Fatal(err)
	}
	prepared := func(v *int64) error { return reader.QueryRow(`EXECUTE p(0)`).Scan(v) }
	var sum int64
	for i := 0; i < 8; i++ { // past the custom plans, into the cached one
		if err := prepared(&sum); err != nil || sum != 125250 {
			t.Fatalf("prepared: %d, %v", sum, err)
		}
	}
	reads := map[string]func(*int64) error{
		"simple":   func(v *int64) error { return reader.QueryRow(`SELECT sum(b) FROM cr`).Scan(v) },
		"index":    func(v *int64) error { return reader.QueryRow(`SELECT 125250 - 250 + b FROM cr WHERE a = 250`).Scan(v) },
		"prepared": prepared,
		"function": func(v *int64) error { return reader.QueryRow(`SELECT cr_sum()`).Scan(v) },
	}
	types := []string{"bigint", "int"}
	n := 0
	for name, read := range reads {
		for _, commit := range []bool{false, true} {
			tx, err := writer.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`ALTER TABLE cr ALTER b TYPE ` + types[n%2]); err != nil {
				t.Fatal(err)
			}
			var got int64
			done := make(chan error, 1)
			go func() { done <- read(&got) }()
			select {
			case err := <-done:
				t.Errorf("%s: did not wait for the ALTER TABLE: %d, %v", name, got, err)
				done <- err
			case <-time.After(300 * time.Millisecond):
			}
			if commit {
				err = tx.Commit()
				n++
			} else {
				err = tx.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || got != 125250 {
				t.Errorf("%s, commit %t: %d, %v; want 125250", name, commit, got, err)
			}
		}
	}
}
